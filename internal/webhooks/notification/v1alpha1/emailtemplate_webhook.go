package v1alpha1

import (
	"context"

	"k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	notificationv1alpha1 "go.miloapis.com/milo/pkg/apis/notification/v1alpha1"
	"go.miloapis.com/milo/pkg/email/templating"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

var emailTemplateLog = logf.Log.WithName("emailtemplate-resource")

func SetupEmailTemplateWebhooksWithManager(mgr ctrl.Manager, _ string) error {
	emailTemplateLog.Info("Setting up notification.miloapis.com emailtemplates webhooks")

	return ctrl.NewWebhookManagedBy(mgr, &notificationv1alpha1.EmailTemplate{}).
		WithValidator(&EmailTemplateValidator{}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-notification-miloapis-com-v1alpha1-emailtemplate,mutating=false,failurePolicy=fail,sideEffects=None,groups=notification.miloapis.com,resources=emailtemplates,verbs=create;update,versions=v1alpha1,name=vemailtemplate.notification.miloapis.com,admissionReviewVersions={v1,v1beta1},serviceName=milo-controller-manager,servicePort=9443,serviceNamespace=milo-system

type EmailTemplateValidator struct{}

func (v *EmailTemplateValidator) ValidateCreate(ctx context.Context, emailTemplate *notificationv1alpha1.EmailTemplate) (admission.Warnings, error) {
	emailTemplateLog.Info("Validating EmailTemplate", "name", emailTemplate.Name)

	errs := validateEmailTemplateSpec(&emailTemplate.Spec)

	if len(errs) > 0 {
		validationErr := errors.NewInvalid(notificationv1alpha1.SchemeGroupVersion.WithKind("EmailTemplate").GroupKind(), emailTemplate.Name, errs)
		emailTemplateLog.Error(validationErr, "Invalid EmailTemplate")
		return nil, validationErr
	}

	return nil, nil
}

func (v *EmailTemplateValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *notificationv1alpha1.EmailTemplate) (admission.Warnings, error) {
	// For updates we simply re-run the same validation against the new object.
	return v.ValidateCreate(ctx, newObj)
}

func (v *EmailTemplateValidator) ValidateDelete(ctx context.Context, obj *notificationv1alpha1.EmailTemplate) (admission.Warnings, error) {
	// No special validation on delete.
	return nil, nil
}

// validateEmailTemplateSpec checks the bodies a template carries against its declared variables.
// In inline mode it checks both bodies exactly as it did before providerTemplateRef existed; the
// CRD's CEL rules require subject, htmlBody, and textBody to be present. In provider template mode
// the provider renders its own template, so the bodies are optional: a body that is set must still
// be a valid Go template that references only declared variables and every required one.
func validateEmailTemplateSpec(spec *notificationv1alpha1.EmailTemplateSpec) field.ErrorList {
	errs := field.ErrorList{}
	inline := spec.ProviderTemplateRef == nil

	if inline || spec.HTMLBody != "" {
		errs = append(errs, templating.ValidateHTMLTemplate(spec.HTMLBody, spec.Variables)...)
	}
	if inline || spec.TextBody != "" {
		errs = append(errs, templating.ValidateTextTemplate(spec.TextBody, spec.Variables)...)
	}

	return errs
}
