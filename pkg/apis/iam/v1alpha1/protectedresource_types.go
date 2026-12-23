package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ProtectedResourceSpec defines the desired state of ProtectedResource
// +kubebuilder:validation:XValidation:rule="!has(self.fieldPermissions) || self.fieldPermissions.all(f, f.permission in self.permissions)",message="every fieldPermissions permission must also be listed in permissions"
type ProtectedResourceSpec struct {
	// ServiceRef references the service definition this protected resource belongs to.
	// +kubebuilder:validation:Required
	ServiceRef ServiceReference `json:"serviceRef"`

	// The kind of the resource.
	// This will be in the format `Workload`.
	// +kubebuilder:validation:Required
	Kind string `json:"kind"`

	// The singular form for the resource type, e.g. 'workload'. Must follow
	// camelCase format.
	// +kubebuilder:validation:Required
	Singular string `json:"singular"`

	// The plural form for the resource type, e.g. 'workloads'. Must follow
	// camelCase format.
	// +kubebuilder:validation:Required
	Plural string `json:"plural"`

	// A list of resources that are registered with the platform that may be a
	// parent to the resource. Permissions may be bound to a parent resource so
	// they can be inherited down the resource hierarchy.
	// +kubebuilder:validation:Optional
	ParentResources []ParentResourceRef `json:"parentResources,omitempty"`

	// A list of permissions that are associated with the resource.
	// +kubebuilder:validation:Required
	Permissions []string `json:"permissions"`

	// Subresources declares permissions for individual subresources, such as status.
	// With subresource authorization enabled in the authorization provider, these
	// permissions are independent of the resource's Permissions. Permission names
	// have the form service/resource/subresource.verb, using ServiceRef.Name and
	// Plural for service and resource. Without that feature enabled, authorization
	// continues to use the base resource's permissions.
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=name
	Subresources []SubresourceDefinition `json:"subresources,omitempty"`

	// FieldPermissions lets a role change single fields of the resource without
	// the patch permission on all of it. Each entry ties one of Permissions to a
	// field. Someone without patch may send a JSON merge patch when a role
	// grants them the permission of every field it changes. Someone with patch
	// isn't affected.
	//
	// The API server doesn't check field permissions yet, so declaring one has no
	// effect.
	//
	// Example - let a role change only an organization's company name:
	//
	//	permissions:
	//	- get
	//	- patch
	//	- patch-contact-info-business-name
	//	fieldPermissions:
	//	- permission: patch-contact-info-business-name
	//	  fieldPath: spec.contactInfo.businessName
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=8
	// +listType=map
	// +listMapKey=permission
	FieldPermissions []FieldPermission `json:"fieldPermissions,omitempty"`
}

// FieldPermission ties a permission to the one field it allows changing.
type FieldPermission struct {
	// Permission is the name of the permission, such as
	// patch-contact-info-email. It must also be listed in the resource's
	// permissions. A role grants it as
	// service/resource.patch-contact-info-email. The name must start with
	// "patch-", because fields change only through patch: setting and clearing a
	// field both need this permission.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^patch-[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Permission string `json:"permission"`

	// FieldPath is the full path of the field, such as spec.contactInfo.email.
	// The permission covers the field and everything below it. Only fields under
	// spec are allowed, and a path can't select items of a list.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^spec(\.[a-zA-Z][a-zA-Z0-9]*)+$`
	FieldPath string `json:"fieldPath"`
}

// SubresourceDefinition declares the verbs available on one resource subresource.
// A subresource shares the owning resource's identity and parent hierarchy.
type SubresourceDefinition struct {
	// Name is a single subresource name, such as status or scale.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Permissions lists the verbs supported by this subresource. Each verb is
	// granted separately: patch does not imply update, and update does not imply
	// patch. For example, status with the patch verb defines the permission
	// service/resource/status.patch.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:Pattern=`^[a-z][a-z0-9-]*$`
	// +listType=set
	Permissions []string `json:"permissions"`
}

// ProtectedResourceStatus defines the observed state of ProtectedResource
type ProtectedResourceStatus struct {
	// Conditions provide conditions that represent the current status of the ProtectedResource.
	// +kubebuilder:default={{type: "Ready", status: "Unknown", reason: "Unknown", message: "Waiting for control plane to reconcile", lastTransitionTime: "1970-01-01T00:00:00Z"}}
	// +kubebuilder:validation:Optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ObservedGeneration is the most recent generation observed for this ProtectedResource. It corresponds to the
	// ProtectedResource's generation, which is updated on mutation by the API Server.
	// +kubebuilder:validation:Optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// ProtectedResource is the Schema for the protectedresources API
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Kind",type="string",JSONPath=".spec.kind"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:resource:path=protectedresources,scope=Cluster,singular=protectedresource
// +kubebuilder:metadata:annotations="discovery.miloapis.com/parent-contexts=Platform"
type ProtectedResource struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ProtectedResourceSpec   `json:"spec,omitempty"`
	Status ProtectedResourceStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// ProtectedResourceList contains a list of ProtectedResource
type ProtectedResourceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ProtectedResource `json:"items"`
}

// ParentResourceRef defines the reference to a parent resource
type ParentResourceRef struct {
	// APIGroup is the group for the resource being referenced.
	// If APIGroup is not specified, the specified Kind must be in the core API group.
	// For any other third-party types, APIGroup is required.
	// +kubebuilder:validation:Optional
	APIGroup string `json:"apiGroup,omitempty"`
	// Kind is the type of resource being referenced.
	// +kubebuilder:validation:Required
	Kind string `json:"kind"`
}

// ServiceReference holds a reference to a service definition.
type ServiceReference struct {
	// Name is the resource name of the service definition.
	// +kubebuilder:validation:Required
	Name string `json:"name"`
}
