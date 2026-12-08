package v1alpha1

import (
	"context"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
)

func personalOrganizationOwner(org *resourcemanagerv1alpha1.Organization) *metav1.OwnerReference {
	ref := metav1.GetControllerOfNoCopy(org)
	if ref == nil || ref.Kind != "User" {
		return nil
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	if err != nil || gv.Group != iamv1alpha1.SchemeGroupVersion.Group {
		return nil
	}
	return ref
}

func (v *OrganizationValidator) validatePersonalOrganizationDelete(ctx context.Context, org *resourcemanagerv1alpha1.Organization) error {
	owner := personalOrganizationOwner(org)
	if owner == nil {
		return nil
	}
	allowed, err := v.personalOrganizationReleased(ctx, owner)
	if err != nil {
		return err
	}
	if allowed {
		return nil
	}
	return apierrors.NewForbidden(
		resourcemanagerv1alpha1.Resource("organizations"),
		org.Name,
		fmt.Errorf("a personal organization is deleted with its user and cannot be deleted directly"),
	)
}

func (v *OrganizationValidator) validatePersonalOrganizationOwnerUpdate(ctx context.Context, oldOrg, newOrg *resourcemanagerv1alpha1.Organization) (field.ErrorList, error) {
	oldOwner := personalOrganizationOwner(oldOrg)
	if oldOwner == nil {
		return nil, nil
	}
	if newOwner := personalOrganizationOwner(newOrg); newOwner != nil && newOwner.UID == oldOwner.UID && newOwner.Name == oldOwner.Name {
		return nil, nil
	}
	allowed, err := v.personalOrganizationReleased(ctx, oldOwner)
	if err != nil {
		return nil, err
	}
	if allowed {
		return nil, nil
	}
	return field.ErrorList{field.Forbidden(
		field.NewPath("metadata", "ownerReferences"),
		"the user that owns a personal organization cannot be removed or changed",
	)}, nil
}

func (v *OrganizationValidator) personalOrganizationReleased(ctx context.Context, owner *metav1.OwnerReference) (bool, error) {
	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to get request from context: %w", err)
	}
	if slices.Contains(req.UserInfo.Groups, "system:masters") {
		return true, nil
	}

	var user iamv1alpha1.User
	if err := v.apiReader.Get(ctx, client.ObjectKey{Name: owner.Name}, &user); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		organizationlog.Error(err, "failed to get the user that owns a personal organization", "user", owner.Name)
		return false, apierrors.NewInternalError(fmt.Errorf("failed to get the user that owns the organization: %w", err))
	}
	return user.UID != owner.UID || user.DeletionTimestamp != nil, nil
}
