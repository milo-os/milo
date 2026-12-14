package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"

	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	notificationv1alpha1 "go.miloapis.com/milo/pkg/apis/notification/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
)

// runtimeScheme serves the fake clients of every test file in this package, so
// it stays out of any one webhook's test file.
var runtimeScheme = runtime.NewScheme()

func init() {
	utilruntime.Must(iamv1alpha1.AddToScheme(runtimeScheme))
	utilruntime.Must(resourcemanagerv1alpha1.AddToScheme(runtimeScheme))
	utilruntime.Must(notificationv1alpha1.AddToScheme(runtimeScheme))
}
