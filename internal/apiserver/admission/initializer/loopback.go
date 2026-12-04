// milo/pkg/apiserver/admission/initializer/loopback.go
package initializer

import (
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/client-go/rest"

	"go.miloapis.com/milo/internal/apiserver/projectstate"
	"go.miloapis.com/milo/internal/apiserver/storage/storagemode"
	"go.miloapis.com/milo/pkg/server/access"
)

// Local duck-typed interface: any plugin with this method will match.
type wantsLoopback interface {
	SetLoopbackConfig(*rest.Config)
}

type LoopbackInitializer struct {
	Loopback *rest.Config
}

func (i LoopbackInitializer) Initialize(p admission.Interface) {
	if w, ok := p.(wantsLoopback); ok && i.Loopback != nil {
		w.SetLoopbackConfig(i.Loopback)
	}
}

// Local duck-typed interface: any plugin with this method will match.
type wantsObjectConvertor interface {
	SetObjectConvertor(runtime.ObjectConvertor)
}

// ObjectConvertorInitializer injects an ObjectConvertor into admission plugins
// that want one. Milo passes the legacy scheme so the quota plugin can convert
// internal native types to their external versioned form before policy
// evaluation.
type ObjectConvertorInitializer struct {
	Convertor runtime.ObjectConvertor
}

func (i ObjectConvertorInitializer) Initialize(p admission.Interface) {
	if w, ok := p.(wantsObjectConvertor); ok && i.Convertor != nil {
		w.SetObjectConvertor(i.Convertor)
	}
}

// Local duck-typed interface: any plugin with this method will match.
type wantsProjectStates interface {
	SetProjectStates(*projectstate.Cache)
}

// ProjectStatesInitializer injects the API server's shared view of Projects
// into admission plugins that want one, so the process keeps one watch of
// Projects for every reader.
type ProjectStatesInitializer struct {
	States *projectstate.Cache
}

func (i ProjectStatesInitializer) Initialize(p admission.Interface) {
	if w, ok := p.(wantsProjectStates); ok && i.States != nil {
		w.SetProjectStates(i.States)
	}
}

// Local duck-typed interface: any plugin with this method will match.
type wantsAccessRules interface {
	SetAccessRules(*access.Rules)
}

// AccessRulesInitializer injects the API server's access rules into
// admission plugins that want them.
type AccessRulesInitializer struct {
	Rules *access.Rules
}

func (i AccessRulesInitializer) Initialize(p admission.Interface) {
	if w, ok := p.(wantsAccessRules); ok && i.Rules != nil {
		w.SetAccessRules(i.Rules)
	}
}

// Local duck-typed interface: any plugin with this method will match.
type wantsStorageGuard interface {
	SetStorageGuard(interface{ WriteErr() error })
}

// StorageGuardInitializer injects the guard that makes the API server's
// storage read-only into admission plugins that write through loopback, so
// they refuse a request rather than retry a write the storage refuses.
type StorageGuardInitializer struct {
	Guard *storagemode.Guard
}

func (i StorageGuardInitializer) Initialize(p admission.Interface) {
	if w, ok := p.(wantsStorageGuard); ok && i.Guard != nil {
		w.SetStorageGuard(i.Guard)
	}
}
