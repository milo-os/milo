// Command leader holds a Lease in Milo with client-go's leader election, as
// Milo's controllers do, over one long-lived connection through the Service.
// It logs when it starts leading and exits when it loses the Lease, so the
// storage cutover test can tell whether a move cost a controller its
// leadership.
package main

import (
	"context"
	"os"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/klog/v2"
)

func main() {
	token, err := os.ReadFile("/certs/token")
	if err != nil {
		klog.Fatal(err)
	}
	client := kubernetes.NewForConfigOrDie(&rest.Config{
		Host:            "https://milo-apiserver.milo.svc:6443",
		BearerToken:     strings.TrimSpace(string(token)),
		TLSClientConfig: rest.TLSClientConfig{CAFile: "/certs/serving.crt"},
	})
	identity, _ := os.Hostname()
	lock := &resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Namespace: "default", Name: "leader"},
		Client:     client.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: identity},
	}
	// Leader election's default durations, which Milo's controller-manager
	// uses.
	leaderelection.RunOrDie(context.Background(), leaderelection.LeaderElectionConfig{
		Lock:          lock,
		LeaseDuration: 15 * time.Second,
		RenewDeadline: 10 * time.Second,
		RetryPeriod:   2 * time.Second,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(context.Context) { klog.Info("started leading") },
			OnStoppedLeading: func() {
				klog.Info("lost leadership")
				os.Exit(1)
			},
		},
	})
}
