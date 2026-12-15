package sessions

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	identityv1alpha1 "go.miloapis.com/milo/pkg/apis/identity/v1alpha1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	authuser "k8s.io/apiserver/pkg/authentication/user"
	apirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/transport"
)

// Config controls how the provider talks to the remote sessions API **always via a remote URL**.
//
// We no longer assume in-cluster aggregated discovery. Instead we take a
// ProviderURL and force client-go to talk to that host with the right TLS/SNI
// while still injecting X-Remote-* via WrapTransport.
//
// Notes:
// - BaseConfig is used as a template for timeouts/proxies/etc.
// - We require proper SNI (ServerName from ProviderURL).
// - If you use mTLS for the front-proxy trust, set ClientCert/Key.
//

type Config struct {
	BaseConfig *rest.Config

	ProviderURL string

	CAFile         string
	ClientCertFile string
	ClientKeyFile  string

	Timeout     time.Duration
	Retries     int
	ExtrasAllow map[string]struct{}
}

// defaultRetryDelay is the wait before the second try; each later wait doubles.
const defaultRetryDelay = 100 * time.Millisecond

type DynamicProvider struct {
	base        *rest.Config
	gvr         schema.GroupVersionResource
	to          time.Duration
	retries     int
	retryDelay  time.Duration
	allowExtras map[string]struct{}
}

func NewDynamicProvider(cfg Config) (*DynamicProvider, error) {
	if cfg.ProviderURL == "" {
		return nil, fmt.Errorf("ProviderURL is required")
	}

	// Build from scratch
	base := &rest.Config{}
	base.Host = cfg.ProviderURL

	var sni string
	if u, err := url.Parse(cfg.ProviderURL); err == nil {
		sni = u.Hostname()
	}

	// Wire TLS from files
	base.TLSClientConfig = rest.TLSClientConfig{
		CAFile:   cfg.CAFile,
		CertFile: cfg.ClientCertFile,
		KeyFile:  cfg.ClientKeyFile,
		// We enforce verification; set Insecure=true only for dev
		Insecure:   false,
		ServerName: sni,
	}

	// Respect our explicit timeout
	if cfg.Timeout > 0 {
		base.Timeout = cfg.Timeout
	}

	gvr := identityv1alpha1.SchemeGroupVersion.WithResource("sessions")

	return &DynamicProvider{
		base:        base,
		gvr:         gvr,
		to:          cfg.Timeout,
		retries:     max(0, cfg.Retries),
		retryDelay:  defaultRetryDelay,
		allowExtras: cfg.ExtrasAllow,
	}, nil
}

// dynForUser creates a per-call client-go dynamic.Interface that forwards identity via X-Remote-*.
func (b *DynamicProvider) dynForUser(ctx context.Context) (dynamic.Interface, error) {
	u, ok := apirequest.UserFrom(ctx)
	if !ok || u == nil {
		return nil, fmt.Errorf("no user in context")
	}
	cfg := rest.CopyConfig(b.base)
	if b.to > 0 {
		cfg.Timeout = b.to
	}
	prev := cfg.WrapTransport
	cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		if prev != nil {
			rt = prev(rt)
		}
		return transport.NewAuthProxyRoundTripper(
			u.GetName(),
			u.GetUID(),
			u.GetGroups(),
			b.filterExtras(u.GetExtra()),
			rt,
		)
	}
	return dynamic.NewForConfig(cfg)
}

func (b *DynamicProvider) filterExtras(src map[string][]string) map[string][]string {
	if len(b.allowExtras) == 0 || len(src) == 0 {
		return nil
	}
	out := make(map[string][]string, len(src))
	for k, v := range src {
		if _, ok := b.allowExtras[k]; ok {
			out[k] = v
		}
	}
	return out
}

// ---- Public API ----

func (b *DynamicProvider) ListSessions(ctx context.Context, _ authuser.Info, opts *metav1.ListOptions) (*identityv1alpha1.SessionList, error) {
	if opts == nil {
		opts = &metav1.ListOptions{}
	}
	dyn, err := b.dynForUser(ctx)
	if err != nil {
		return nil, err
	}
	var ul *unstructured.UnstructuredList
	if err := b.withRetries(ctx, func() (err error) {
		ul, err = dyn.Resource(b.gvr).List(ctx, *opts)
		return err
	}); err != nil {
		return nil, err
	}
	out := new(identityv1alpha1.SessionList)
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(ul.UnstructuredContent(), out); err != nil {
		return nil, err
	}
	return out, nil
}

func (b *DynamicProvider) GetSession(ctx context.Context, _ authuser.Info, name string) (*identityv1alpha1.Session, error) {
	dyn, err := b.dynForUser(ctx)
	if err != nil {
		return nil, err
	}
	var uobj *unstructured.Unstructured
	if err := b.withRetries(ctx, func() (err error) {
		uobj, err = dyn.Resource(b.gvr).Get(ctx, name, metav1.GetOptions{})
		return err
	}); err != nil {
		return nil, err
	}
	out := new(identityv1alpha1.Session)
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(uobj.UnstructuredContent(), out); err != nil {
		return nil, err
	}
	return out, nil
}

func (b *DynamicProvider) DeleteSession(ctx context.Context, _ authuser.Info, name string) error {
	dyn, err := b.dynForUser(ctx)
	if err != nil {
		return err
	}
	mayBeDeleted := false
	return b.withRetries(ctx, func() error {
		err := dyn.Resource(b.gvr).Delete(ctx, name, metav1.DeleteOptions{})
		if mayBeDeleted && apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil && mayHaveApplied(err) {
			mayBeDeleted = true
		}
		return err
	})
}

// mayHaveApplied reports whether a failed try may still have reached the
// provider and done its work: the connection failed, the call timed out, or the
// provider failed after acting. A 503 or 429 means the provider turned the call
// away.
func mayHaveApplied(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return true
	}
	return apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || apierrors.IsInternalError(err)
}

// withRetries calls try until it succeeds, gets a definite answer, runs out of
// tries or the request ends. It waits retryDelay before the second try and
// doubles the wait before each try after that.
func (b *DynamicProvider) withRetries(ctx context.Context, try func() error) error {
	delay := b.retryDelay
	for i := 0; ; i++ {
		err := try()
		if err == nil || !isRetryable(err) || i >= b.retries {
			return err
		}
		if !waitOrDone(ctx, delay) {
			return err
		}
		delay *= 2
	}
}

// waitOrDone waits for d and reports false if the request ended first.
func waitOrDone(ctx context.Context, d time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// isRetryable reports whether another try could change the outcome. Network
// failures and a backend that is overloaded or unavailable may recover; any other
// API status (not found, forbidden, bad request, ...) is a definite answer, and
// so is a request that was cancelled or ran out of time.
func isRetryable(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return true
	}
	return apierrors.IsServerTimeout(err) ||
		apierrors.IsServiceUnavailable(err) ||
		apierrors.IsTimeout(err) ||
		apierrors.IsTooManyRequests(err) ||
		apierrors.IsInternalError(err)
}

// small util
func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
