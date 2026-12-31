// SPDX-License-Identifier: AGPL-3.0-only
// Provenance-includes-location: https://github.com/kubernetes/kubernetes/blob/v1.31.3/cmd/kube-controller-manager/app/controllermanager.go
// Provenance-includes-license: Apache-2.0
// Provenance-includes-copyright: The Kubernetes Authors.
package app

import (
	"context"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/blang/semver/v4"
	"github.com/spf13/cobra"
	authorizationv1 "k8s.io/api/authorization/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/apiserver/pkg/server/healthz"
	"k8s.io/apiserver/pkg/server/mux"
	apiservercompat "k8s.io/apiserver/pkg/util/compatibility"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	cacheddiscovery "k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/informers"
	v1core "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/metadata"
	metadatainformer "k8s.io/client-go/metadata/metadatainformer"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	certutil "k8s.io/client-go/util/cert"
	cliflag "k8s.io/component-base/cli/flag"
	"k8s.io/component-base/cli/globalflag"
	basecompatibility "k8s.io/component-base/compatibility"
	"k8s.io/component-base/configz"
	"k8s.io/component-base/featuregate"
	"k8s.io/component-base/logs"
	logsapi "k8s.io/component-base/logs/api/v1"
	metricsfeatures "k8s.io/component-base/metrics/features"
	controllersmetrics "k8s.io/component-base/metrics/prometheus/controllers"
	"k8s.io/component-base/metrics/prometheus/slis"
	"k8s.io/component-base/term"
	"k8s.io/component-base/version"
	"k8s.io/component-base/version/verflag"
	genericcontrollermanager "k8s.io/controller-manager/app"
	"k8s.io/controller-manager/controller"
	"k8s.io/controller-manager/pkg/clientbuilder"
	controllerhealthz "k8s.io/controller-manager/pkg/healthz"
	"k8s.io/controller-manager/pkg/informerfactory"
	"k8s.io/controller-manager/pkg/leadermigration"
	"k8s.io/klog/v2"
	configv1alpha1 "k8s.io/kube-controller-manager/config/v1alpha1"
	"k8s.io/kubernetes/cmd/kube-controller-manager/app/config"
	"k8s.io/kubernetes/cmd/kube-controller-manager/app/options"
	"k8s.io/kubernetes/cmd/kube-controller-manager/names"
	kubectrlmgrconfig "k8s.io/kubernetes/pkg/controller/apis/config"
	kubectrlmgrconfigscheme "k8s.io/kubernetes/pkg/controller/apis/config/scheme"
	garbagecollector "k8s.io/kubernetes/pkg/controller/garbagecollector"
	kubefeatures "k8s.io/kubernetes/pkg/features"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/log"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	// Register JSON logging format
	_ "k8s.io/component-base/logs/json/register"

	// Import features package to register Milo feature gates via init()
	_ "go.miloapis.com/milo/pkg/features"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	controlplane "go.miloapis.com/milo/internal/control-plane"
	agreementscontroller "go.miloapis.com/milo/internal/controllers/agreements"
	iamcontroller "go.miloapis.com/milo/internal/controllers/iam"
	notescontroller "go.miloapis.com/milo/internal/controllers/notes"
	notificationcontroller "go.miloapis.com/milo/internal/controllers/notification"
	remoteapiservicecontroller "go.miloapis.com/milo/internal/controllers/remoteapiservice"
	resourcemanagercontroller "go.miloapis.com/milo/internal/controllers/resourcemanager"
	"go.miloapis.com/milo/internal/emaildomain"
	infracluster "go.miloapis.com/milo/internal/infra-cluster"
	quotacontroller "go.miloapis.com/milo/internal/quota/controllers"
	iamv1alpha1webhook "go.miloapis.com/milo/internal/webhooks/iam/v1alpha1"
	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
	crmv1alpha1 "go.miloapis.com/milo/pkg/apis/crm/v1alpha1"
	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	identityv1alpha1 "go.miloapis.com/milo/pkg/apis/identity/v1alpha1"
	infrastructurev1alpha1 "go.miloapis.com/milo/pkg/apis/infrastructure/v1alpha1"
	notesv1alpha1 "go.miloapis.com/milo/pkg/apis/notes/v1alpha1"
	notificationv1alpha1 "go.miloapis.com/milo/pkg/apis/notification/v1alpha1"
	quotav1alpha1 "go.miloapis.com/milo/pkg/apis/quota/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
	miloprovider "go.miloapis.com/milo/pkg/multicluster-runtime/milo"
	apiregistrationv1 "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"
)

var (
	// Scheme is the runtime Scheme to which all API types are registered.
	Scheme = runtime.NewScheme()

	// SystemNamespace is the namespace to use for system components and resources
	// that are automatically created to run the system.
	SystemNamespace string

	// OrganizationOwnerRoleName is the name of the role that will be used to grant organization owner permissions.
	OrganizationOwnerRoleName string

	// OrganizationOwnerRoleNamespace is the namespace where the organization owner role is located.
	// This allows service providers to configure where owner roles are stored.
	OrganizationOwnerRoleNamespace string

	// ProjectOwnerRoleName is the name of the role that will be used to grant project owner permissions.
	ProjectOwnerRoleName string

	// ProjectOwnerRoleNamespace is the namespace where the project owner role is located.
	// This allows service providers to configure where owner roles are stored.
	ProjectOwnerRoleNamespace string

	// GetInvitationRoleName is the name of the role that will be used to grant get invitation permissions.
	GetInvitationRoleName string

	// AcceptInvitationRoleName is the name of the role that will be used to grant accept invitation permissions.
	AcceptInvitationRoleName string

	// VerifiedEmailProviderIDs lists the identity providers whose username is an email address they verified.
	VerifiedEmailProviderIDs []string

	// UserInvitationEmailTemplate is the template for the user invitation email.
	UserInvitationEmailTemplate string

	UserInvitationEmailRecipientInterval  time.Duration
	UserInvitationEmailOrganizationLimit  int
	UserInvitationEmailOrganizationWindow time.Duration

	// OrganizationMemberJoinedEmailTemplate is the template for the email that tells organization owners someone joined.
	OrganizationMemberJoinedEmailTemplate string

	// EmailDomainJoiningRecheckInterval is how often an organization offering
	// membership by email domain has its project Domains checked again.
	EmailDomainJoiningRecheckInterval time.Duration
	// EmailDomainJoiningMaxConcurrentReconciles is how many organizations the
	// email domain joining controller reconciles at once.
	EmailDomainJoiningMaxConcurrentReconciles int

	// UserWaitlistPendingEmailTemplate is the template for the waitlist pending email.
	UserWaitlistPendingEmailTemplate string
	// UserWaitlistApprovedEmailTemplate is the template for the waitlist approved email. Empty sends none.
	UserWaitlistApprovedEmailTemplate string
	// UserWaitlistRejectedEmailTemplate is the template for the waitlist rejected email.
	UserWaitlistRejectedEmailTemplate string
	// PlatformInvitationEmailTemplate is the template for the platform invitation email.
	PlatformInvitationEmailTemplate string

	// ProjectSuspensionRetentionWindowDays is how many days a project may
	// remain suspended before it is automatically deleted.
	ProjectSuspensionRetentionWindowDays int

	// ProjectSuspensionNotificationDays lists the "days until deletion"
	// thresholds at which a warning e-mail is sent to a suspended project's
	// organization contact, in addition to the notice sent immediately upon
	// suspension.
	ProjectSuspensionNotificationDays []int

	// ProjectSuspensionDeletionWarningEmailTemplate is the template used to
	// warn a suspended project's organization about upcoming deletion.
	ProjectSuspensionDeletionWarningEmailTemplate string

	// ProjectSuspensionDeletionWarningEmailNamespace is the namespace
	// suspension deletion warning Email resources are created in, kept as a
	// stable, centralized audit trail.
	ProjectSuspensionDeletionWarningEmailNamespace string

	// ProjectSuspensionWarningExcludedReasons lists the suspension reasons for
	// which countdown deletion warning e-mails are not sent. Projects suspended
	// for these reasons still count down to auto-deletion after the retention
	// window; only the customer-facing warning e-mail is suppressed.
	ProjectSuspensionWarningExcludedReasons []string

	// ProjectEventUser is the user the controller manager impersonates, with
	// the target project's parent context, when it creates Project lifecycle
	// events in Milo. Milo authorizes the event create as this user alone, so
	// it must be bound to a role in Milo that allows creating events (see
	// config/services/resourcemanager/project-events).
	ProjectEventUser string

	QuotaMaxConcurrentReconciles int
	// QuotaProviderMaxConcurrentReconciles is how many projects the quota system's provider engages at once.
	QuotaProviderMaxConcurrentReconciles int

	// WaitlistRelatedResourcesNamespace is the namespace that contains the waitlist related resources.
	WaitlistRelatedResourcesNamespace string

	// PlatformInvitationActionUrl is the action url for the platform invitation email.
	PlatformInvitationEmailVariableActionUrl string

	// AssignableRolesNamespace is an extra namespace that the system allows to be used for assignable roles.
	AssignableRolesNamespace string

	// OrganizationMembershipSelfDeleteRoleName is the name of the role that will be used to grant organization membership self delete permissions.
	OrganizationMembershipSelfDeleteRoleName string

	// OrganizationMembershipSelfDeleteRoleNamespace is the namespace where the organization membership self delete role is located.
	// This allows service providers to configure where self delete roles are stored.
	OrganizationMembershipSelfDeleteRoleNamespace string

	// NoteCreatorEditorRoleName is the name of the role that will be used to grant note creator edit permissions.
	NoteCreatorEditorRoleName string

	// UserContactNamespace is the namespace where user contacts will be created/managed.
	// When a User is created, the UserContactController will create or update Contacts in this namespace.
	UserContactNamespace string
)

func init() {
	utilruntime.Must(logsapi.AddFeatureGates(utilfeature.DefaultMutableFeatureGate))
	utilruntime.Must(metricsfeatures.AddFeatureGates(utilfeature.DefaultMutableFeatureGate))
	// Enable JSON logging support by default
	utilfeature.DefaultMutableFeatureGate.Set("LoggingBetaOptions=true")
	utilruntime.Must(corev1.AddToScheme(Scheme))
	// The organization webhooks create SubjectAccessReviews through the manager's client.
	utilruntime.Must(authorizationv1.AddToScheme(Scheme))

	// Add Milo API types to the global scheme
	utilruntime.Must(resourcemanagerv1alpha1.AddToScheme(Scheme))
	utilruntime.Must(agreementsv1alpha1.AddToScheme(Scheme))
	utilruntime.Must(infrastructurev1alpha1.AddToScheme(Scheme))
	utilruntime.Must(iamv1alpha1.AddToScheme(Scheme))
	utilruntime.Must(identityv1alpha1.AddToScheme(Scheme))
	utilruntime.Must(notesv1alpha1.AddToScheme(Scheme))
	utilruntime.Must(notificationv1alpha1.AddToScheme(Scheme))
	utilruntime.Must(crmv1alpha1.AddToScheme(Scheme))
	utilruntime.Must(quotav1alpha1.AddToScheme(Scheme))
	utilruntime.Must(billingv1alpha1.AddToScheme(Scheme))
	utilruntime.Must(apiregistrationv1.AddToScheme(Scheme))
}

const (
	// ControllerStartJitter is the Jitter used when starting controller managers
	ControllerStartJitter = 1.0
	// ConfigzName is the name used for registering datum-controller-manager /configz.
	ConfigzName = "datumcontrollermanager.config.k8s.io"
)

// ControllerLoopMode is the datum-controller-manager's mode of running controller loops that are cloud provider dependent
type ControllerLoopMode int

const (
	// IncludeCloudLoops means the datum-controller-manager include the controller loops that are cloud provider dependent
	IncludeCloudLoops ControllerLoopMode = iota
	// ExternalLoops means the datum-controller-manager exclude the controller loops that are cloud provider dependent
	ExternalLoops
)

// NewCommand creates a *cobra.Command object with default parameters
func NewCommand() *cobra.Command {
	_, _ = apiservercompat.DefaultComponentGlobalsRegistry.ComponentGlobalsOrRegister(
		basecompatibility.DefaultKubeComponent, apiservercompat.DefaultBuildEffectiveVersion(), utilfeature.DefaultMutableFeatureGate)

	s, err := NewOptions()
	if err != nil {
		klog.Background().Error(err, "Unable to initialize command options")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}
	s.Generic.LeaderElection.ResourceName = "datum-controller-manager"
	s.Generic.LeaderElection.ResourceNamespace = SystemNamespace

	cmd := &cobra.Command{
		Use:   "controller-manager",
		Short: "Manages all Milo API resources",
		Long:  `The Milo controller manager is responsible for running controllers that manage Milo resources.`,
		PersistentPreRunE: func(*cobra.Command, []string) error {
			// silence client-go warnings.
			// datum-controller-manager generically watches APIs (including deprecated ones),
			// and CI ensures it works properly against matching kube-apiserver versions.
			restclient.SetDefaultWarningHandler(restclient.NoWarnings{})
			// makes sure feature gates are set before RunE.
			return s.ComponentGlobalsRegistry.Set()
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			verflag.PrintAndExitIfRequested()

			// Activate logging as soon as possible, after that
			// show flags with the final logging configuration.
			if err := logsapi.ValidateAndApply(s.Logs, utilfeature.DefaultFeatureGate); err != nil {
				return err
			}
			cliflag.PrintFlags(cmd.Flags())

			// Default owner role namespaces to SystemNamespace if not explicitly set
			if OrganizationOwnerRoleNamespace == "" {
				OrganizationOwnerRoleNamespace = SystemNamespace
			}
			if ProjectOwnerRoleNamespace == "" {
				ProjectOwnerRoleNamespace = SystemNamespace
			}
			for _, warning := range ownerRoleNamespaceWarnings(OrganizationOwnerRoleNamespace, ProjectOwnerRoleNamespace, AssignableRolesNamespace) {
				klog.Warning(warning)
			}

			c, err := s.Config(cmd.Context(), KnownControllers(), nil, ControllerAliases())
			if err != nil {
				return err
			}

			// add feature enablement metrics
			fg := s.ComponentGlobalsRegistry.FeatureGateFor(basecompatibility.DefaultKubeComponent)
			fg.(featuregate.MutableFeatureGate).AddMetrics()
			return Run(genericapiserver.SetupSignalContext(), c.Complete(), s)
		},
		Args: func(cmd *cobra.Command, args []string) error {
			for _, arg := range args {
				if len(arg) > 0 {
					return fmt.Errorf("%q does not take any arguments, got %q", cmd.CommandPath(), args)
				}
			}
			return nil
		},
	}

	fs := cmd.Flags()
	var namedFlagSets cliflag.NamedFlagSets
	s.Generic.AddFlags(&namedFlagSets, KnownControllers(), nil, ControllerAliases())
	s.SecureServing.AddFlags(namedFlagSets.FlagSet("secure serving"))

	// Are these needed?
	s.Authentication.AddFlags(namedFlagSets.FlagSet("authentication"))
	s.Authorization.AddFlags(namedFlagSets.FlagSet("authorization"))
	// s.CSRSigningController.AddFlags(fss.FlagSet(names.CertificateSigningRequestSigningController))
	s.GarbageCollectorController.AddFlags(namedFlagSets.FlagSet(names.GarbageCollectorController))
	s.NamespaceController.AddFlags(namedFlagSets.FlagSet(names.NamespaceController))
	s.ValidatingAdmissionPolicyStatusController.AddFlags(namedFlagSets.FlagSet(names.ValidatingAdmissionPolicyStatusController))
	s.Metrics.AddFlags(namedFlagSets.FlagSet("metrics"))
	logsapi.AddFlags(s.Logs, namedFlagSets.FlagSet("logs"))

	// Are these needed?
	fs.StringVar(&s.Master, "master", s.Master, "The address of the Kubernetes API server (overrides any value in kubeconfig).")
	fs.StringVar(&s.Generic.ClientConnection.Kubeconfig, "kubeconfig", s.Generic.ClientConnection.Kubeconfig, "Path to kubeconfig file with authorization and master location information (the master location can be overridden by the master flag).")
	// TODO: Investigate why these aren't showing up in the help output
	fs.StringVar(&SystemNamespace, "system-namespace", "milo-system", "The namespace to use for system components and resources that are automatically created to run the system.")
	fs.StringVar(&OrganizationOwnerRoleName, "organization-owner-role-name", "resourcemanager.miloapis.com-organizationowner", "The name of the role that will be used to grant organization owner permissions.")
	fs.StringVar(&OrganizationOwnerRoleNamespace, "organization-owner-role-namespace", "", "The namespace where the organization owner role is located. Defaults to system-namespace if not specified. Set it to --assignable-roles-namespace so owners can make other members owners through the organization API.")
	fs.StringVar(&ProjectOwnerRoleName, "project-owner-role-name", "resourcemanager.miloapis.com-projectowner", "The name of the role that will be used to grant project owner permissions.")
	fs.StringVar(&ProjectOwnerRoleNamespace, "project-owner-role-namespace", "", "The namespace where the project owner role is located. Defaults to system-namespace if not specified. Set it to --assignable-roles-namespace so organization-scope callers can bind the project owner role.")
	fs.StringVar(&GetInvitationRoleName, "get-invitation-role-name", "iam.miloapis.com-getinvitation", "The name of the role that will be used to grant get invitation permissions.")
	fs.StringVar(&AcceptInvitationRoleName, "accept-invitation-role-name", "iam.miloapis.com-acceptinvitation", "The name of the role that will be used to grant accept invitation permissions.")
	fs.StringSliceVar(&VerifiedEmailProviderIDs, "verified-email-provider-ids", nil, "Comma-separated IDs of the identity providers whose username is an email address they verified, such as Google. Users can change their own email only to an address from one of these providers. Leave out providers whose username is a login name, such as GitHub. If empty, users cannot change their own email.")
	fs.StringVar(&UserInvitationEmailTemplate, "user-invitation-email-template", "emailtemplates.notification.miloapis.com-userinvitationemailtemplate", "The name of the template that will be used to send the user invitation email.")
	fs.DurationVar(&UserInvitationEmailRecipientInterval, "user-invitation-email-recipient-interval", iamv1alpha1webhook.DefaultUserInvitationEmailRecipientInterval, "The shortest time between two invitation emails an organization sends to the same address. Creating a UserInvitation sooner is refused with 429 Too Many Requests. Set to 0 to disable.")
	fs.IntVar(&UserInvitationEmailOrganizationLimit, "user-invitation-email-organization-limit", iamv1alpha1webhook.DefaultUserInvitationEmailOrganizationLimit, "The most invitation emails an organization can send within --user-invitation-email-organization-window. Creating a UserInvitation over the limit is refused with 429 Too Many Requests. Set to 0 to disable.")
	fs.DurationVar(&UserInvitationEmailOrganizationWindow, "user-invitation-email-organization-window", iamv1alpha1webhook.DefaultUserInvitationEmailOrganizationWindow, "The rolling window --user-invitation-email-organization-limit counts invitation emails over.")
	fs.DurationVar(&EmailDomainJoiningRecheckInterval, "email-domain-joining-recheck-interval", iamcontroller.DefaultEmailDomainRecheckInterval, "How often an organization that offers membership by email domain has its project Domains checked again, plus up to a fifth more at random so rechecks spread out. Only used when the EmailDomainJoining feature gate is enabled.")
	fs.IntVar(&EmailDomainJoiningMaxConcurrentReconciles, "email-domain-joining-max-concurrent-reconciles", iamcontroller.DefaultEmailDomainJoiningMaxConcurrentReconciles, "How many organizations the email domain joining controller reconciles at once. Only used when the EmailDomainJoining feature gate is enabled.")
	fs.StringVar(&OrganizationMemberJoinedEmailTemplate, "organization-member-joined-email-template", "emailtemplates.notification.miloapis.com-organizationmemberjoinedemailtemplate", "The name of the template that will be used to tell organization owners that someone joined. Only used when the MemberJoinedEmails feature gate is enabled; set to an empty string to send no such emails.")
	fs.StringVar(&UserWaitlistPendingEmailTemplate, "user-waitlist-pending-email-template", "emailtemplates.notification.miloapis.com-userwaitlistemailtemplate", "The name of the template that will be used to send the waitlist pending email.")
	fs.StringVar(&UserWaitlistApprovedEmailTemplate, "user-waitlist-approved-email-template", "emailtemplates.notification.miloapis.com-userwelcomeemailtemplate", "The name of the template that will be used to send the waitlist approved email, which welcomes a user once they are approved. Set to an empty string to send no such emails. While it is empty, every approved user who has not been sent one yet is marked as never to get one, including users approved earlier who have not verified their email address. Setting a template again later does not send it to them.")
	fs.StringVar(&UserWaitlistRejectedEmailTemplate, "user-waitlist-rejected-email-template", "emailtemplates.notification.miloapis.com-userrejectedemailtemplate", "The name of the template that will be used to send the waitlist rejected email.")
	fs.StringVar(&PlatformInvitationEmailTemplate, "platform-invitation-email-template", "emailtemplates.notification.miloapis.com-platforminvitationemailtemplate", "The name of the template that will be used to send the platform invitation email.")
	fs.IntVar(&ProjectSuspensionRetentionWindowDays, "project-suspension-retention-window-days", 30, "How many days a project may remain suspended before it is automatically deleted.")
	fs.IntSliceVar(&ProjectSuspensionNotificationDays, "project-suspension-notification-days", []int{7, 3, 1}, "Days-until-deletion thresholds at which a warning e-mail is sent to a suspended project's organization contact, in addition to the notice sent immediately upon suspension.")
	fs.StringVar(&ProjectSuspensionDeletionWarningEmailTemplate, "project-suspension-deletion-warning-email-template", "emailtemplates.notification.miloapis.com-projectsuspensiondeletionwarningemailtemplate", "The name of the template used to warn a suspended project's organization about upcoming deletion.")
	fs.StringVar(&ProjectSuspensionDeletionWarningEmailNamespace, "project-suspension-deletion-warning-email-namespace", "milo-system", "The namespace suspension deletion warning Email resources are created in, kept as a stable, centralized audit trail.")
	fs.StringSliceVar(&ProjectSuspensionWarningExcludedReasons, "project-suspension-warning-excluded-reasons", []string{"Fraud", "Abuse"}, "Comma-separated suspension reasons for which countdown deletion warning e-mails are NOT sent (e.g. Fraud,Abuse). Projects suspended for these reasons still auto-delete after the retention window.")
	fs.StringVar(&ProjectEventUser, "project-event-user", resourcemanagercontroller.DefaultProjectEventUser, "The user the controller manager impersonates in Milo when it creates Project lifecycle events, such as Suspended and Reinstated. Milo must let this user create core/v1 events; the binding shipped in config/services/resourcemanager/project-events names the default.")
	fs.IntVar(&QuotaMaxConcurrentReconciles, "quota-max-concurrent-reconciles", 1, "The number of AllowanceBuckets and the number of ResourceClaims the quota controllers reconcile in parallel.")
	fs.IntVar(&QuotaProviderMaxConcurrentReconciles, "quota-provider-max-concurrent-reconciles", 1, "The number of projects the quota system's provider engages at once after this controller manager takes the lease.")
	fs.StringVar(&WaitlistRelatedResourcesNamespace, "waitlist-related-resources-namespace", "milo-system", "The namespace that contains the waitlist related resources.")
	fs.StringVar(&PlatformInvitationEmailVariableActionUrl, "platform-invitation-email-variable-action-url", "https://cloud.datum.net", "The action url for the platform invitation email.")
	fs.StringVar(&OrganizationMembershipSelfDeleteRoleName, "organization-membership-self-delete-role-name", "organizationmembership-self-delete", "The name of the role that will be used to grant organization membership self delete actions.")
	fs.StringVar(&OrganizationMembershipSelfDeleteRoleNamespace, "organization-membership-self-delete-role-namespace", "milo-system", "The namespace where the organization membership self delete role is located. Defaults to system-namespace if not specified.")
	fs.StringVar(&NoteCreatorEditorRoleName, "note-creator-editor-role-name", "notes-creator-editor", "The name of the role that will be used to grant note creator edit permissions.")

	fs.IntVar(&s.ControllerRuntimeWebhookPort, "controller-runtime-webhook-port", 9443, "The port to use for the controller-runtime webhook server.")

	fs.StringVar(&AssignableRolesNamespace, "assignable-roles-namespace", "datum-cloud", "An extra namespace that the system allows to be used for assignable roles. Organization-scope callers can assign only roles from this namespace.")

	s.InfraCluster.AddFlags(namedFlagSets.FlagSet("Infrastructure Cluster"))
	s.ControlPlane.AddFlags(namedFlagSets.FlagSet("Control Plane"))

	verflag.AddFlags(namedFlagSets.FlagSet("global"))
	globalflag.AddGlobalFlags(namedFlagSets.FlagSet("global"), cmd.Name(), logs.SkipLoggingConfigurationFlags())
	utilfeature.DefaultMutableFeatureGate.AddFlag(namedFlagSets.FlagSet("feature gates"))
	for _, f := range namedFlagSets.FlagSets {
		fs.AddFlagSet(f)
	}

	cols, _, _ := term.TerminalSize(cmd.OutOrStdout())
	cliflag.SetUsageAndHelpFunc(cmd, namedFlagSets, cols)

	return cmd
}

// ResyncPeriod returns a function which generates a duration each time it is
// invoked; this is so that multiple controllers don't get into lock-step and all
// hammer the apiserver with list requests simultaneously.
func ResyncPeriod(c *config.CompletedConfig) func() time.Duration {
	return func() time.Duration {
		factor := rand.Float64() + 1
		return time.Duration(float64(c.ComponentConfig.Generic.MinResyncPeriod.Nanoseconds()) * factor)
	}
}

// Options defines the configuration options available for modifying the
// behavior of the controller manager.
type Options struct {
	*options.KubeControllerManagerOptions

	InfraCluster *infracluster.Options
	ControlPlane *controlplane.Options

	// The port to use for the controller-runtime webhook server.
	ControllerRuntimeWebhookPort int
}

// NewOptions creates a new Options object with default values.
func NewOptions() (*Options, error) {
	baseOpts, err := options.NewKubeControllerManagerOptions()
	if err != nil {
		return nil, err
	}

	opts := &Options{
		KubeControllerManagerOptions: baseOpts,
		InfraCluster: &infracluster.Options{
			KubeconfigFile: baseOpts.Generic.ClientConnection.Kubeconfig,
		},
		ControlPlane: &controlplane.Options{},
	}

	return opts, nil
}

// Run runs the KubeControllerManagerOptions.
func Run(ctx context.Context, c *config.CompletedConfig, opts *Options) error {
	logger := klog.FromContext(ctx)
	stopCh := ctx.Done()

	// To help debugging, immediately log version
	logger.Info("Starting", "version", version.Get())

	logger.Info("Golang settings", "GOGC", os.Getenv("GOGC"), "GOMAXPROCS", os.Getenv("GOMAXPROCS"), "GOTRACEBACK", os.Getenv("GOTRACEBACK"))

	// Start events processing pipeline.
	c.EventBroadcaster.StartStructuredLogging(0)
	c.EventBroadcaster.StartRecordingToSink(&v1core.EventSinkImpl{Interface: c.Client.CoreV1().Events("")})
	defer c.EventBroadcaster.Shutdown()

	if cfgz, err := configz.New(ConfigzName); err != nil {
		logger.Error(err, "Unable to register configz")
	} else if externalConfig, err := kubectrlmgrconfigscheme.Scheme.ConvertToVersion(&c.ComponentConfig, configv1alpha1.SchemeGroupVersion); err != nil {
		logger.Error(err, "Unable to convert configz")
	} else if err := cfgz.Set(externalConfig); err != nil {
		logger.Error(err, "Unable to set configz")
	}

	log.SetLogger(logger)

	// Setup any healthz checks we will want to use.
	var checks []healthz.HealthChecker
	var electionChecker *leaderelection.HealthzAdaptor
	if c.ComponentConfig.Generic.LeaderElection.LeaderElect {
		electionChecker = leaderelection.NewLeaderHealthzAdaptor(time.Second * 20)
		checks = append(checks, electionChecker)
	}
	healthzHandler := controllerhealthz.NewMutableHealthzHandler(checks...)

	// Start the controller manager HTTP server
	// unsecuredMux is the handler for these controller *after* authn/authz filters have been applied
	var unsecuredMux *mux.PathRecorderMux
	if c.SecureServing != nil {
		unsecuredMux = genericcontrollermanager.NewBaseHandler(&c.ComponentConfig.Generic.Debugging, healthzHandler)
		slis.SLIMetricsWithReset{}.Install(unsecuredMux)
		installMetricsHandler(unsecuredMux)

		handler := genericcontrollermanager.BuildHandlerChain(unsecuredMux, &c.Authorization, &c.Authentication)
		// TODO: handle stoppedCh and listenerStoppedCh returned by c.SecureServing.Serve
		if _, _, err := c.SecureServing.Serve(handler, 0, stopCh); err != nil {
			return err
		}
	}

	clientBuilder, rootClientBuilder := createClientBuilders(logger, c)

	// When leader election is enabled, webhooks run on every replica (before
	// election) so Service endpoints stay healthy. Controllers remain leader-only.
	webhooksOnAllReplicas := c.ComponentConfig.Generic.LeaderElection.LeaderElect &&
		opts.ControlPlane.Scope == controlplane.ScopeCore

	run := func(ctx context.Context, controllerDescriptors map[string]*ControllerDescriptor) {
		controllerContext, err := CreateControllerContext(ctx, c, rootClientBuilder, clientBuilder)
		if err != nil {
			logger.Error(err, "Error building controller context")
			klog.FlushAndExit(klog.ExitFlushTimeout, 1)
		}

		// Create a controller manager for the core control plane.
		//
		// TODO: Refactor how we handle controller registration so we can easily
		//       scope controllers to a specific control plane.
		if opts.ControlPlane.Scope == controlplane.ScopeCore {
			// Get a client for the infrastructure cluster and start the cluster's cache informers.
			// This allows controllers to manage resources and watch for changes in the infrastructure
			// cluster.
			infraClient, err := opts.InfraCluster.GetClient()
			if err != nil {
				logger.Error(err, "Error building infrastructure cluster client")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			infraCluster, err := cluster.New(infraClient, func(o *cluster.Options) {
				o.Scheme = Scheme
				o.Cache = cache.Options{
					DefaultTransform: cache.TransformStripManagedFields(),
				}
			})
			if err != nil {
				logger.Error(err, "Error building infrastructure cluster")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}
			ctrlConfig, err := buildControllerRuntimeConfig(opts)
			if err != nil {
				logger.Error(err, "Error building controller manager config")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			webhookPort := opts.ControllerRuntimeWebhookPort
			if webhooksOnAllReplicas {
				// Webhooks already listen on all replicas; avoid binding 9443 twice.
				webhookPort = 0
			}

			// TODO: This is a hack to get the controller manager to start. We should
			//       find a better way to use the controller manager framework to manage
			//       controllers.
			ctrl, err := controllerruntime.NewManager(
				ctrlConfig,
				controllerruntime.Options{
					// Leader election is handled further up the stack.
					LeaderElection: false,
					Scheme:         Scheme,
					// Strip managedFields from every cached object to cut per-object
					// heap. Reconcilers do not read managedFields.
					Cache: cache.Options{
						DefaultTransform: cache.TransformStripManagedFields(),
					},
					// The existing controller manage endpoint already exposes a health
					// probe endpoint. We can disable this one to avoid conflicts.
					HealthProbeBindAddress: "0",
					// The existing controller manage endpoint already exposes a metrics
					// endpoint. We can disable this one to avoid conflicts.
					Metrics: metricsserver.Options{
						BindAddress: "0",
					},
					// Use the same REST mapper as the controller context to share the
					// cached API discovery across the webhook manager and controllers.
					MapperProvider: func(c *restclient.Config, httpClient *http.Client) (meta.RESTMapper, error) {
						return controllerContext.RESTMapper, nil
					},
					// Wrap the webhook server with ClusterAwareServer to automatically inject
					// project control plane context from UserInfo.Extra into the request context.
					// This allows webhook handlers to use mccontext.ClusterFrom(ctx) to determine
					// which project control plane the request is targeting.
					WebhookServer: newClusterAwareWebhookServer(opts, webhookPort),
				},
			)
			if err != nil {
				logger.Error(err, "Error building controller manager")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			projectCtrl := resourcemanagercontroller.ProjectController{
				ControlPlaneClient: ctrl.GetClient(),
				InfraClient:        infraCluster.GetClient(),
			}
			if err := projectCtrl.SetupWithManager(ctrl, infraCluster); err != nil {
				logger.Error(err, "Error setting up project controller")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			projectSuspensionCtrl := resourcemanagercontroller.ProjectSuspensionPropagatorController{
				Client:           ctrl.GetClient(),
				ProjectEventUser: ProjectEventUser,
			}
			if err := projectSuspensionCtrl.SetupWithManager(ctrl); err != nil {
				logger.Error(err, "Error setting up project suspension controller")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			serviceAccountSuspensionCtrl := resourcemanagercontroller.ProjectServiceAccountSuspensionController{
				Client:        ctrl.GetClient(),
				ProjectClient: resourcemanagercontroller.NewProjectClientFunc(ctrl.GetConfig(), Scheme),
			}
			if err := serviceAccountSuspensionCtrl.SetupWithManager(ctrl); err != nil {
				logger.Error(err, "Error setting up project service account suspension controller")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			warningExcludedReasons := make([]resourcemanagerv1alpha1.ProjectSuspensionReason, 0, len(ProjectSuspensionWarningExcludedReasons))
			for _, reason := range ProjectSuspensionWarningExcludedReasons {
				warningExcludedReasons = append(warningExcludedReasons, resourcemanagerv1alpha1.ProjectSuspensionReason(reason))
			}

			projectSuspensionEscalationCtrl := resourcemanagercontroller.ProjectSuspensionEscalationController{
				Client:                    ctrl.GetClient(),
				RetentionWindowDays:       ProjectSuspensionRetentionWindowDays,
				NotificationDaysRemaining: ProjectSuspensionNotificationDays,
				EmailTemplateName:         ProjectSuspensionDeletionWarningEmailTemplate,
				EmailNamespace:            ProjectSuspensionDeletionWarningEmailNamespace,
				WarningExcludedReasons:    warningExcludedReasons,
			}
			if err := projectSuspensionEscalationCtrl.SetupWithManager(ctrl); err != nil {
				logger.Error(err, "Error setting up project suspension escalation controller")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			organizationCtrl := resourcemanagercontroller.OrganizationController{
				Client:             ctrl.GetClient(),
				OwnerRoleName:      OrganizationOwnerRoleName,
				OwnerRoleNamespace: OrganizationOwnerRoleNamespace,
			}
			if err := organizationCtrl.SetupWithManager(ctrl); err != nil {
				logger.Error(err, "Error setting up organization controller")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			organizationMembershipCtrl := resourcemanagercontroller.OrganizationMembershipController{
				Client:                  ctrl.GetClient(),
				SelfDeleteRoleName:      OrganizationMembershipSelfDeleteRoleName,
				SelfDeleteRoleNamespace: OrganizationMembershipSelfDeleteRoleNamespace,
			}
			if err := organizationMembershipCtrl.SetupWithManager(ctrl); err != nil {
				logger.Error(err, "Error setting up organization membership controller")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			if err := setupPolicyBindingLifecycle(ctrl); err != nil {
				logger.Error(err, "Error setting up the policy binding lifecycle controllers")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			groupCtrl := iamcontroller.GroupController{
				Client: ctrl.GetClient(),
			}
			if err := groupCtrl.SetupWithManager(ctrl); err != nil {
				logger.Error(err, "Error setting up group controller")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			platformInvitationCtrl := iamcontroller.PlatformInvitationController{
				Client:                              ctrl.GetClient(),
				PlatformInvitationEmailTemplateName: PlatformInvitationEmailTemplate,
				WaitlistRelatedResourcesNamespace:   WaitlistRelatedResourcesNamespace,
				EmailVariables: iamcontroller.PlatformInvitationEmailVariables{
					ActionUrl: PlatformInvitationEmailVariableActionUrl,
				},
			}
			if err := platformInvitationCtrl.SetupWithManager(ctrl); err != nil {
				logger.Error(err, "Error setting up platform invitation controller")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			// Quota enforcement requires cross-cluster coordination
			logger.Info("Creating multicluster manager for quota system")

			// Quota operations require higher rate limits to handle cross-cluster coordination
			quotaDynamicConfig := *ctrlConfig
			quotaDynamicConfig.QPS = 500
			quotaDynamicConfig.Burst = 1000

			dynamicClient, err := dynamic.NewForConfig(&quotaDynamicConfig)
			if err != nil {
				logger.Error(err, "Error creating dynamic client for quota controllers")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			// Provider enables dynamic discovery of project control planes for cross-cluster quota enforcement
			provider, err := miloprovider.New(ctrl, miloprovider.Options{
				ClusterOptions: []cluster.Option{
					func(o *cluster.Options) {
						o.Scheme = Scheme
						o.Cache = cache.Options{
							ByObject: map[client.Object]cache.ByObject{
								&quotav1alpha1.ResourceClaim{}:   {},
								&quotav1alpha1.ResourceGrant{}:   {},
								&quotav1alpha1.AllowanceBucket{}: {},
							},
							DefaultTransform:            cache.TransformStripManagedFields(),
							ReaderFailOnMissingInformer: true,
						}
					},
				},
				InternalServiceDiscovery: false, // Use Project resources for user-facing API
				ProjectRestConfig:        ctrlConfig,
				PrestartInformers:        []client.Object{&quotav1alpha1.ResourceClaim{}, &quotav1alpha1.ResourceGrant{}, &quotav1alpha1.AllowanceBucket{}},
				MaxConcurrentReconciles:  QuotaProviderMaxConcurrentReconciles,
			})
			if err != nil {
				logger.Error(err, "Error creating Milo provider for multicluster quota")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			// provider is passed through WithoutAutoStart/EngageAlways instead of
			// directly to mcmanager.New so cluster engagement runs on every
			// controller-manager replica, not only the elected leader -- see the
			// TODO in pkg/multicluster-runtime/milo/nonleader.go
			// (datum-cloud/compute#117).
			mcMgr, err := newQuotaManager(ctrlConfig, miloprovider.WithoutAutoStart(provider), logger.WithName("multicluster"), controllerContext.RESTMapper)
			if err != nil {
				logger.Error(err, "Error creating multicluster manager")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			if err := miloprovider.EngageAlways(mcMgr, provider); err != nil {
				logger.Error(err, "Error wiring multicluster quota provider engagement")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			if err := quotacontroller.SetupQuotaControllers(mcMgr, dynamicClient, logger.WithName("quota"), QuotaMaxConcurrentReconciles); err != nil {
				logger.Error(err, "Error setting up quota controllers")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			// Engage local cluster before starting to prevent race conditions with informer initialization.
			// Local cluster ("") hosts ResourceRegistrations and core quota resources.
			logger.Info("Engaging local cluster for quota controllers")
			localCluster := mcMgr.GetLocalManager()
			if err := mcMgr.Engage(ctx, "", localCluster); err != nil {
				logger.Error(err, "Error engaging local cluster")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}
			logger.Info("Local cluster engaged successfully")

			if !webhooksOnAllReplicas {
				if err := registerCoreControlPlaneWebhooks(ctrl, mcMgr); err != nil {
					logger.Error(err, "Error setting up core control plane webhooks")
					klog.FlushAndExit(klog.ExitFlushTimeout, 1)
				}
			}

			// The multicluster manager automatically starts the provider because
			// Provider implements multicluster.ProviderRunnable (Start method).
			go func() {
				logger.Info("Starting multicluster manager for quota system")
				if err := mcMgr.Start(ctx); err != nil {
					// Exit deterministically (code 1) and flush logs instead of
					// panicking (which exits 2 with a stack that obscures the
					// real cause, e.g. a missed graceful-shutdown deadline under
					// load). FlushAndExit terminates the process, stopping the
					// sibling managers and releasing the leader lease.
					logger.Error(err, "Multicluster manager failed; shutting down controller-manager")
					klog.FlushAndExit(klog.ExitFlushTimeout, 1)
				}
			}()

			userCtrl := iamcontroller.UserController{
				Client: ctrl.GetClient(),
			}
			if err := userCtrl.SetupWithManager(ctrl); err != nil {
				logger.Error(err, "Error setting up user controller")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			// TODO: remove entire controller init once ArgoCD sensor is deployed.
			userSlackWebhookURL := os.Getenv("MILO_USER_SLACK_WEBHOOK_URL")
			if userSlackWebhookURL == "" {
				logger.Info("MILO_USER_SLACK_WEBHOOK_URL not set; user Slack notification controller will be disabled")
			} else {
				userSlackCtrl := iamcontroller.UserSlackNotificationController{
					Client:          ctrl.GetClient(),
					SlackWebhookURL: userSlackWebhookURL,
				}
				if err := userSlackCtrl.SetupWithManager(ctrl); err != nil {
					logger.Error(err, "Error setting up user Slack notification controller")
					klog.FlushAndExit(klog.ExitFlushTimeout, 1)
				}
			}

			userWaitlistCtrl := iamcontroller.UserWaitlistController{
				Client:                    ctrl.GetClient(),
				SystemNamespace:           SystemNamespace,
				PendingEmailTemplateName:  UserWaitlistPendingEmailTemplate,
				ApprovedEmailTemplateName: UserWaitlistApprovedEmailTemplate,
				RejectedEmailTemplateName: UserWaitlistRejectedEmailTemplate,
			}
			if err := userWaitlistCtrl.SetupWithManager(ctrl); err != nil {
				logger.Error(err, "Error setting up user waitlist controller")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			// UserContactController manages the relationship between Users and Contacts.
			// It ensures that when a User is created, a corresponding Contact exists with a reference to the User.
			userContactNamespace := UserContactNamespace
			if userContactNamespace == "" {
				userContactNamespace = SystemNamespace
			}
			userContactCtrl := iamcontroller.UserContactController{
				Client:           ctrl.GetClient(),
				ContactNamespace: userContactNamespace,
			}
			if err := userContactCtrl.SetupWithManager(ctrl); err != nil {
				logger.Error(err, "Error setting up user contact controller")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			// ContactGroupEnrollmentController automatically enrolls new Contacts into
			// the ContactGroups configured by ContactGroupEnrollmentPolicy resources.
			contactGroupEnrollmentCtrl := notificationcontroller.ContactGroupEnrollmentController{
				Client: ctrl.GetClient(),
			}
			if err := contactGroupEnrollmentCtrl.SetupWithManager(ctrl); err != nil {
				logger.Error(err, "Error setting up contact group enrollment controller")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			userInvitationCtrl := iamcontroller.UserInvitationController{
				Client:                          ctrl.GetClient(),
				SystemNamespace:                 SystemNamespace,
				GetInvitationRoleName:           GetInvitationRoleName,
				AcceptInvitationRoleName:        AcceptInvitationRoleName,
				UserInvitationEmailTemplateName: UserInvitationEmailTemplate,
				MemberJoinedEmailTemplateName:   OrganizationMemberJoinedEmailTemplate,
				OrganizationOwnerRoleName:       OrganizationOwnerRoleName,
				OrganizationOwnerRoleNamespace:  OrganizationOwnerRoleNamespace,
			}
			if err := userInvitationCtrl.SetupWithManager(ctrl); err != nil {
				logger.Error(err, "Error setting up user invitation controller")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			emailDomainJoiningCtrl := iamcontroller.EmailDomainJoiningController{
				Client:                  ctrl.GetClient(),
				Verifier:                emaildomain.NewVerifier(ctrl.GetClient(), ctrl.GetConfig()),
				RecheckInterval:         EmailDomainJoiningRecheckInterval,
				MaxConcurrentReconciles: EmailDomainJoiningMaxConcurrentReconciles,
			}
			if err := emailDomainJoiningCtrl.SetupWithManager(ctrl); err != nil {
				logger.Error(err, "Error setting up email domain joining controller")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			noteCtrl := notescontroller.NoteController{
				Client:                     ctrl.GetClient(),
				CreatorEditorRoleName:      NoteCreatorEditorRoleName,
				CreatorEditorRoleNamespace: SystemNamespace,
			}
			if err := noteCtrl.SetupWithManager(ctrl); err != nil {
				logger.Error(err, "Error setting up note controller")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			clusterNoteCtrl := notescontroller.ClusterNoteController{
				Client:                     ctrl.GetClient(),
				CreatorEditorRoleName:      NoteCreatorEditorRoleName,
				CreatorEditorRoleNamespace: SystemNamespace,
			}
			if err := clusterNoteCtrl.SetupWithManager(ctrl); err != nil {
				logger.Error(err, "Error setting up clusternote controller")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			// Agreements: each revision's content hash, each document's current
			// revision, and the TermsAccepted condition on users and
			// organizations. Off unless the Agreements feature gate is enabled.
			if enabled, err := agreementscontroller.SetupWithManagerIfEnabled(ctrl, utilfeature.DefaultFeatureGate); err != nil {
				logger.Error(err, "Error setting up agreements controllers")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			} else if !enabled {
				logger.Info("Agreements feature gate is disabled; not starting the agreements controllers")
			}

			reconciler := &remoteapiservicecontroller.RemoteAPIServiceAvailabilityReconciler{
				Client:      ctrl.GetClient(),
				Reason:      "Remote",
				Message:     "Availability managed by custom controller",
				ResyncEvery: 0, // or time.Hour if you want periodic reaffirmation
			}
			if err := reconciler.SetupWithManager(ctrl); err != nil {
				logger.Error(err, "Error setting up remote API service availability reconciler")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}

			go func() {
				if err := infraCluster.Start(ctx); err != nil {
					logger.Error(err, "Infrastructure cluster failed; shutting down controller-manager")
					klog.FlushAndExit(klog.ExitFlushTimeout, 1)
				}
			}()

			go func() {
				if err := ctrl.Start(ctx); err != nil {
					logger.Error(err, "Controller manager failed; shutting down controller-manager")
					klog.FlushAndExit(klog.ExitFlushTimeout, 1)
				}
			}()
		}

		if err := StartControllers(ctx, controllerContext, controllerDescriptors, unsecuredMux, healthzHandler); err != nil {
			logger.Error(err, "Error starting controllers")
			klog.FlushAndExit(klog.ExitFlushTimeout, 1)
		}

		controllerContext.InformerFactory.Start(stopCh)
		controllerContext.ObjectOrMetadataInformerFactory.Start(stopCh)
		close(controllerContext.InformersStarted)

		<-ctx.Done()
	}

	// No leader election, run directly
	if !c.ComponentConfig.Generic.LeaderElection.LeaderElect {
		controllerDescriptors := NewControllerDescriptors()
		run(ctx, controllerDescriptors)
		return nil
	}

	if webhooksOnAllReplicas {
		if err := startCoreControlPlaneWebhooks(ctx, opts, rootClientBuilder, logger); err != nil {
			logger.Error(err, "Error starting core control plane webhooks")
			return err
		}
	}

	id, err := os.Hostname()
	if err != nil {
		return err
	}

	// add a uniquifier so that two processes on the same host don't accidentally both become active
	id = id + "_" + string(uuid.NewUUID())

	// leaderMigrator will be non-nil if and only if Leader Migration is enabled.
	var leaderMigrator *leadermigration.LeaderMigrator = nil

	// If leader migration is enabled, create the LeaderMigrator and prepare for migration
	if leadermigration.Enabled(&c.ComponentConfig.Generic) {
		logger.Info("starting leader migration")

		leaderMigrator = leadermigration.NewLeaderMigrator(&c.ComponentConfig.Generic.LeaderMigration,
			"datum-controller-manager")
	}

	if utilfeature.DefaultFeatureGate.Enabled(kubefeatures.CoordinatedLeaderElection) {
		binaryVersion, err := semver.ParseTolerant(apiservercompat.DefaultComponentGlobalsRegistry.EffectiveVersionFor(basecompatibility.DefaultKubeComponent).BinaryVersion().String())
		if err != nil {
			return err
		}
		emulationVersion, err := semver.ParseTolerant(apiservercompat.DefaultComponentGlobalsRegistry.EffectiveVersionFor(basecompatibility.DefaultKubeComponent).EmulationVersion().String())
		if err != nil {
			return err
		}

		// Start lease candidate controller for coordinated leader election
		leaseCandidate, waitForSync, err := leaderelection.NewCandidate(
			c.Client,
			"datum-system",
			id,
			"datum-controller-manager",
			binaryVersion.FinalizeVersion(),
			emulationVersion.FinalizeVersion(),
			coordinationv1.OldestEmulationVersion,
		)
		if err != nil {
			return err
		}
		healthzHandler.AddHealthChecker(healthz.NewInformerSyncHealthz(waitForSync))

		go leaseCandidate.Run(ctx)
	}

	// A rollout deletes the leader's pod last when the leader marks it.
	leaderPod := startLeaderPodMarker(ctx, logger)

	var elections sync.WaitGroup

	// Start the main lock
	elections.Add(1)
	go func() {
		defer elections.Done()
		leaderElectAndRun(ctx, c, id, electionChecker,
			c.ComponentConfig.Generic.LeaderElection.ResourceLock,
			c.ComponentConfig.Generic.LeaderElection.ResourceName,
			leaderelection.LeaderCallbacks{
				OnStartedLeading: markWhileLeading(leaderPod, logger, func(ctx context.Context) {
					controllerDescriptors := NewControllerDescriptors()
					if leaderMigrator != nil {
						// If leader migration is enabled, we should start only non-migrated controllers
						//  for the main lock.
						controllerDescriptors = filteredControllerDescriptors(controllerDescriptors, leaderMigrator.FilterFunc, leadermigration.ControllerNonMigrated)
						logger.Info("leader migration: starting main controllers.")
					}
					run(ctx, controllerDescriptors)
				}),
				OnStoppedLeading: func() {
					if ctx.Err() != nil {
						logger.Info("Released leader lease on shutdown")
						return
					}
					logger.Error(nil, "leaderelection lost")
					klog.FlushAndExit(klog.ExitFlushTimeout, 1)
				},
			})
	}()

	// If Leader Migration is enabled, proceed to attempt the migration lock.
	if leaderMigrator != nil {
		// Wait for Service Account Token Controller to start before acquiring the migration lock.
		// At this point, the main lock must have already been acquired, or the KCM process already exited.
		// We wait for the main lock before acquiring the migration lock to prevent the situation
		//  where KCM instance A holds the main lock while KCM instance B holds the migration lock.
		<-leaderMigrator.MigrationReady

		// Start the migration lock.
		elections.Add(1)
		go func() {
			defer elections.Done()
			leaderElectAndRun(ctx, c, id, electionChecker,
				c.ComponentConfig.Generic.LeaderMigration.ResourceLock,
				c.ComponentConfig.Generic.LeaderMigration.LeaderName,
				leaderelection.LeaderCallbacks{
					OnStartedLeading: func(ctx context.Context) {
						logger.Info("leader migration: starting migrated controllers.")
						controllerDescriptors := NewControllerDescriptors()
						controllerDescriptors = filteredControllerDescriptors(controllerDescriptors, leaderMigrator.FilterFunc, leadermigration.ControllerMigrated)
						// DO NOT start saTokenController under migration lock
						delete(controllerDescriptors, names.ServiceAccountTokenController)
						run(ctx, controllerDescriptors)
					},
					OnStoppedLeading: func() {
						if ctx.Err() != nil {
							logger.Info("Released migration leader lease on shutdown")
							return
						}
						logger.Error(nil, "migration leaderelection lost")
						klog.FlushAndExit(klog.ExitFlushTimeout, 1)
					},
				})
		}()
	}

	<-stopCh
	waitForLeaseRelease(logger, &elections, c.ComponentConfig.Generic.LeaderElection.RenewDeadline.Duration)
	return nil
}

func waitForLeaseRelease(logger klog.Logger, elections *sync.WaitGroup, timeout time.Duration) {
	released := make(chan struct{})
	go func() {
		elections.Wait()
		close(released)
	}()
	select {
	case <-released:
	case <-time.After(timeout):
		logger.Info("Timed out waiting for the leader lease release", "timeout", timeout)
	}
}

// ControllerContext defines the context object for controller
type ControllerContext struct {
	// ClientBuilder will provide a client for this controller to use
	ClientBuilder clientbuilder.ControllerClientBuilder

	// InformerFactory gives access to informers for the controller.
	InformerFactory informers.SharedInformerFactory

	// ObjectOrMetadataInformerFactory gives access to informers for typed resources
	// and dynamic resources by their metadata. All generic controllers currently use
	// object metadata - if a future controller needs access to the full object this
	// would become GenericInformerFactory and take a dynamic client.
	ObjectOrMetadataInformerFactory informerfactory.InformerFactory

	// ComponentConfig provides access to init options for a given controller
	ComponentConfig kubectrlmgrconfig.KubeControllerManagerConfiguration

	// DeferredDiscoveryRESTMapper is a RESTMapper that will defer
	// initialization of the RESTMapper until the first mapping is
	// requested.
	RESTMapper *restmapper.DeferredDiscoveryRESTMapper

	// InformersStarted is closed after all of the controllers have been initialized and are running.  After this point it is safe,
	// for an individual controller to start the shared informers. Before it is closed, they should not.
	InformersStarted chan struct{}

	// ResyncPeriod generates a duration each time it is invoked; this is so that
	// multiple controllers don't get into lock-step and all hammer the apiserver
	// with list requests simultaneously.
	ResyncPeriod func() time.Duration

	// ControllerManagerMetrics provides a proxy to set controller manager specific metrics.
	ControllerManagerMetrics *controllersmetrics.ControllerManagerMetrics

	// GraphBuilder gives an access to dependencyGraphBuilder which keeps tracks of resources in the cluster
	GraphBuilder *garbagecollector.GraphBuilder
}

// IsControllerEnabled checks if the context's controllers enabled or not
func (c ControllerContext) IsControllerEnabled(controllerDescriptor *ControllerDescriptor) bool {
	controllersDisabledByDefault := sets.NewString()
	if controllerDescriptor.IsDisabledByDefault() {
		controllersDisabledByDefault.Insert(controllerDescriptor.Name())
	}
	return genericcontrollermanager.IsControllerEnabled(controllerDescriptor.Name(), controllersDisabledByDefault, c.ComponentConfig.Generic.Controllers)
}

// InitFunc is used to launch a particular controller. It returns a controller
// that can optionally implement other interfaces so that the controller manager
// can support the requested features.
// The returned controller may be nil, which will be considered an anonymous controller
// that requests no additional features from the controller manager.
// Any error returned will cause the controller process to `Fatal`
// The bool indicates whether the controller was enabled.
type InitFunc func(ctx context.Context, controllerContext ControllerContext, controllerName string) (controller controller.Interface, enabled bool, err error)

type ControllerDescriptor struct {
	name                      string
	initFunc                  InitFunc
	requiredFeatureGates      []featuregate.Feature
	aliases                   []string
	isDisabledByDefault       bool
	isCloudProviderController bool
	requiresSpecialHandling   bool
}

func (r *ControllerDescriptor) Name() string {
	return r.name
}

func (r *ControllerDescriptor) GetInitFunc() InitFunc {
	return r.initFunc
}

func (r *ControllerDescriptor) GetRequiredFeatureGates() []featuregate.Feature {
	return append([]featuregate.Feature(nil), r.requiredFeatureGates...)
}

// GetAliases returns aliases to ensure backwards compatibility and should never be removed!
// Only addition of new aliases is allowed, and only when a canonical name is changed (please see CHANGE POLICY of controller names)
func (r *ControllerDescriptor) GetAliases() []string {
	return append([]string(nil), r.aliases...)
}

func (r *ControllerDescriptor) IsDisabledByDefault() bool {
	return r.isDisabledByDefault
}

// KnownControllers returns all known controllers's name
func KnownControllers() []string {
	return sets.StringKeySet(NewControllerDescriptors()).List()
}

// ControllerAliases returns a mapping of aliases to canonical controller names
func ControllerAliases() map[string]string {
	aliases := map[string]string{}
	for name, c := range NewControllerDescriptors() {
		for _, alias := range c.GetAliases() {
			aliases[alias] = name
		}
	}
	return aliases
}

func ControllersDisabledByDefault() []string {
	var controllersDisabledByDefault []string

	for name, c := range NewControllerDescriptors() {
		if c.IsDisabledByDefault() {
			controllersDisabledByDefault = append(controllersDisabledByDefault, name)
		}
	}

	sort.Strings(controllersDisabledByDefault)

	return controllersDisabledByDefault
}

// NewControllerDescriptors is a public map of named controller groups (you can start more than one in an init func)
// paired to their ControllerDescriptor wrapper object that includes InitFunc.
// This allows for structured downstream composition and subdivision.
func NewControllerDescriptors() map[string]*ControllerDescriptor {
	controllers := map[string]*ControllerDescriptor{}
	aliases := sets.NewString()

	// All the controllers must fulfil common constraints, or else we will explode.
	register := func(controllerDesc *ControllerDescriptor) {
		if controllerDesc == nil {
			panic("received nil controller for a registration")
		}
		name := controllerDesc.Name()
		if len(name) == 0 {
			panic("received controller without a name for a registration")
		}
		if _, found := controllers[name]; found {
			panic(fmt.Sprintf("controller name %q was registered twice", name))
		}
		if controllerDesc.GetInitFunc() == nil {
			panic(fmt.Sprintf("controller %q does not have an init function", name))
		}

		for _, alias := range controllerDesc.GetAliases() {
			if aliases.Has(alias) {
				panic(fmt.Sprintf("controller %q has a duplicate alias %q", name, alias))
			}
			aliases.Insert(alias)
		}

		controllers[name] = controllerDesc
	}

	register(newNamespaceControllerDescriptor())
	register(newGarbageCollectorControllerDescriptor())
	// register(newCertificateSigningRequestSigningControllerDescriptor())
	// register(newCertificateSigningRequestApprovingControllerDescriptor())
	// register(newCertificateSigningRequestCleanerControllerDescriptor())

	for _, alias := range aliases.UnsortedList() {
		if _, ok := controllers[alias]; ok {
			panic(fmt.Sprintf("alias %q conflicts with a controller name", alias))
		}
	}

	return controllers
}

// CreateControllerContext creates a context struct containing references to resources needed by the
// controllers such as the cloud provider and clientBuilder. rootClientBuilder is only used for
// the shared-informers client and token controller.
func CreateControllerContext(ctx context.Context, s *config.CompletedConfig, rootClientBuilder, clientBuilder clientbuilder.ControllerClientBuilder) (ControllerContext, error) {
	// Informer transform to trim ManagedFields for memory efficiency.
	trim := func(obj interface{}) (interface{}, error) {
		if accessor, err := meta.Accessor(obj); err == nil {
			if accessor.GetManagedFields() != nil {
				accessor.SetManagedFields(nil)
			}
		}
		return obj, nil
	}

	versionedClient := rootClientBuilder.ClientOrDie("shared-informers")
	sharedInformers := informers.NewSharedInformerFactoryWithOptions(versionedClient, ResyncPeriod(s)(), informers.WithTransform(trim))

	metadataClient := metadata.NewForConfigOrDie(rootClientBuilder.ConfigOrDie("metadata-informers"))
	metadataInformers := metadatainformer.NewSharedInformerFactoryWithOptions(metadataClient, ResyncPeriod(s)(), metadatainformer.WithTransform(trim))

	// If apiserver is not running we should wait for some time and fail only then. This is particularly
	// important when we start apiserver and controller manager at the same time.
	if err := genericcontrollermanager.WaitForAPIServer(versionedClient, 10*time.Second); err != nil {
		return ControllerContext{}, fmt.Errorf("failed to wait for apiserver being healthy: %v", err)
	}

	// Use a discovery client capable of being refreshed.
	discoveryClient := rootClientBuilder.DiscoveryClientOrDie("controller-discovery")
	cachedClient := cacheddiscovery.NewMemCacheClient(discoveryClient)
	restMapper := restmapper.NewDeferredDiscoveryRESTMapper(cachedClient)
	go wait.Until(func() {
		restMapper.Reset()
	}, 30*time.Second, ctx.Done())

	controllerContext := ControllerContext{
		ClientBuilder:                   clientBuilder,
		InformerFactory:                 sharedInformers,
		ObjectOrMetadataInformerFactory: informerfactory.NewInformerFactory(sharedInformers, metadataInformers),
		ComponentConfig:                 s.ComponentConfig,
		RESTMapper:                      restMapper,
		InformersStarted:                make(chan struct{}),
		ResyncPeriod:                    ResyncPeriod(s),
		ControllerManagerMetrics:        controllersmetrics.NewControllerManagerMetrics("datum-controller-manager"),
	}

	if controllerContext.ComponentConfig.GarbageCollectorController.EnableGarbageCollector &&
		controllerContext.IsControllerEnabled(NewControllerDescriptors()[names.GarbageCollectorController]) {
		ignoredResources := make(map[schema.GroupResource]struct{})
		for _, r := range controllerContext.ComponentConfig.GarbageCollectorController.GCIgnoredResources {
			ignoredResources[schema.GroupResource{Group: r.Group, Resource: r.Resource}] = struct{}{}
		}

		controllerContext.GraphBuilder = garbagecollector.NewDependencyGraphBuilder(
			ctx,
			metadataClient,
			controllerContext.RESTMapper,
			ignoredResources,
			controllerContext.ObjectOrMetadataInformerFactory,
			controllerContext.InformersStarted,
		)
	}

	controllersmetrics.Register()
	return controllerContext, nil
}

// StartControllers starts a set of controllers with a specified ControllerContext
func StartControllers(ctx context.Context, controllerCtx ControllerContext, controllerDescriptors map[string]*ControllerDescriptor,
	unsecuredMux *mux.PathRecorderMux, healthzHandler *controllerhealthz.MutableHealthzHandler) error {
	var controllerChecks []healthz.HealthChecker

	// Always start the SA token controller first using a full-power client, since it needs to mint tokens for the rest
	// If this fails, just return here and fail since other controllers won't be able to get credentials.
	if serviceAccountTokenControllerDescriptor, ok := controllerDescriptors[names.ServiceAccountTokenController]; ok {
		check, err := StartController(ctx, controllerCtx, serviceAccountTokenControllerDescriptor, unsecuredMux)
		if err != nil {
			return err
		}
		if check != nil {
			// HealthChecker should be present when controller has started
			controllerChecks = append(controllerChecks, check)
		}
	}

	// Each controller is passed a context where the logger has the name of
	// the controller set through WithName. That name then becomes the prefix of
	// of all log messages emitted by that controller.
	//
	// In StartController, an explicit "controller" key is used instead, for two reasons:
	// - while contextual logging is alpha, klog.LoggerWithName is still a no-op,
	//   so we cannot rely on it yet to add the name
	// - it allows distinguishing between log entries emitted by the controller
	//   and those emitted for it - this is a bit debatable and could be revised.
	for _, controllerDesc := range controllerDescriptors {

		check, err := StartController(ctx, controllerCtx, controllerDesc, unsecuredMux)
		if err != nil {
			return err
		}
		if check != nil {
			// HealthChecker should be present when controller has started
			controllerChecks = append(controllerChecks, check)
		}
	}

	healthzHandler.AddHealthChecker(controllerChecks...)

	return nil
}

// StartController starts a controller with a specified ControllerContext
// and performs required pre- and post- checks/actions
func StartController(ctx context.Context, controllerCtx ControllerContext, controllerDescriptor *ControllerDescriptor,
	unsecuredMux *mux.PathRecorderMux) (healthz.HealthChecker, error) {
	logger := klog.FromContext(ctx)
	controllerName := controllerDescriptor.Name()

	for _, featureGate := range controllerDescriptor.GetRequiredFeatureGates() {
		if !utilfeature.DefaultFeatureGate.Enabled(featureGate) {
			logger.Info("Controller is disabled by a feature gate", "controller", controllerName, "requiredFeatureGates", controllerDescriptor.GetRequiredFeatureGates())
			return nil, nil
		}
	}

	if !controllerCtx.IsControllerEnabled(controllerDescriptor) {
		logger.Info("Warning: controller is disabled", "controller", controllerName)
		return nil, nil
	}

	time.Sleep(wait.Jitter(controllerCtx.ComponentConfig.Generic.ControllerStartInterval.Duration, ControllerStartJitter))

	logger.V(1).Info("Starting controller", "controller", controllerName)

	initFunc := controllerDescriptor.GetInitFunc()
	ctrl, started, err := initFunc(klog.NewContext(ctx, klog.LoggerWithName(logger, controllerName)), controllerCtx, controllerName)
	if err != nil {
		logger.Error(err, "Error starting controller", "controller", controllerName)
		return nil, err
	}
	if !started {
		logger.Info("Warning: skipping controller", "controller", controllerName)
		return nil, nil
	}

	check := controllerhealthz.NamedPingChecker(controllerName)
	if ctrl != nil {
		// check if the controller supports and requests a debugHandler
		// and it needs the unsecuredMux to mount the handler onto.
		if debuggable, ok := ctrl.(controller.Debuggable); ok && unsecuredMux != nil {
			if debugHandler := debuggable.DebuggingHandler(); debugHandler != nil {
				basePath := "/debug/controllers/" + controllerName
				unsecuredMux.UnlistedHandle(basePath, http.StripPrefix(basePath, debugHandler))
				unsecuredMux.UnlistedHandlePrefix(basePath+"/", http.StripPrefix(basePath, debugHandler))
			}
		}
		if healthCheckable, ok := ctrl.(controller.HealthCheckable); ok {
			if realCheck := healthCheckable.HealthChecker(); realCheck != nil {
				check = controllerhealthz.NamedHealthChecker(controllerName, realCheck)
			}
		}
	}

	logger.Info("Started controller", "controller", controllerName)
	return check, nil
}

func readCA(file string) ([]byte, error) {
	rootCA, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	if _, err := certutil.ParseCertsPEM(rootCA); err != nil {
		return nil, err
	}

	return rootCA, err
}

// createClientBuilders creates clientBuilder and rootClientBuilder from the given configuration
func createClientBuilders(logger klog.Logger, c *config.CompletedConfig) (clientBuilder clientbuilder.ControllerClientBuilder, rootClientBuilder clientbuilder.ControllerClientBuilder) {
	rootClientBuilder = clientbuilder.SimpleControllerClientBuilder{
		ClientConfig: c.Kubeconfig,
	}
	if c.ComponentConfig.KubeCloudShared.UseServiceAccountCredentials {
		if len(c.ComponentConfig.SAController.ServiceAccountKeyFile) == 0 {
			// It's possible another controller process is creating the tokens for us.
			// If one isn't, we'll timeout and exit when our client builder is unable to create the tokens.
			logger.Info("Warning: --use-service-account-credentials was specified without providing a --service-account-private-key-file")
		}

		clientBuilder = clientbuilder.NewDynamicClientBuilder(
			restclient.AnonymousClientConfig(c.Kubeconfig),
			c.Client.CoreV1(),
			metav1.NamespaceSystem)
	} else {
		clientBuilder = rootClientBuilder
	}
	return
}

// leaderElectAndRun runs the leader election, and runs the callbacks once the leader lease is acquired.
// TODO: extract this function into staging/controller-manager
func leaderElectAndRun(ctx context.Context, c *config.CompletedConfig, lockIdentity string, electionChecker *leaderelection.HealthzAdaptor, resourceLock string, leaseName string, callbacks leaderelection.LeaderCallbacks) {
	logger := klog.FromContext(ctx)
	rl, err := resourcelock.NewFromKubeconfig(resourceLock,
		c.ComponentConfig.Generic.LeaderElection.ResourceNamespace,
		leaseName,
		resourcelock.ResourceLockConfig{
			Identity:      lockIdentity,
			EventRecorder: c.EventRecorder,
		},
		leaderElectionRestConfig(c.Kubeconfig),
		c.ComponentConfig.Generic.LeaderElection.RenewDeadline.Duration)
	if err != nil {
		logger.Error(err, "Error creating lock")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}

	leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
		Lock:            rl,
		LeaseDuration:   c.ComponentConfig.Generic.LeaderElection.LeaseDuration.Duration,
		RenewDeadline:   c.ComponentConfig.Generic.LeaderElection.RenewDeadline.Duration,
		RetryPeriod:     c.ComponentConfig.Generic.LeaderElection.RetryPeriod.Duration,
		Callbacks:       callbacks,
		WatchDog:        electionChecker,
		Name:            leaseName,
		ReleaseOnCancel: true,
		Coordinated:     utilfeature.DefaultFeatureGate.Enabled(kubefeatures.CoordinatedLeaderElection),
	})
}

const (
	leaderElectionQPS   = 5
	leaderElectionBurst = 10
)

func leaderElectionRestConfig(base *restclient.Config) *restclient.Config {
	cfg := restclient.CopyConfig(base)
	cfg.RateLimiter = nil
	cfg.QPS = leaderElectionQPS
	cfg.Burst = leaderElectionBurst
	cfg.Dial = (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext
	return cfg
}

// filteredControllerDescriptors returns all controllerDescriptors after filtering through filterFunc.
func filteredControllerDescriptors(controllerDescriptors map[string]*ControllerDescriptor, filterFunc leadermigration.FilterFunc, expected leadermigration.FilterResult) map[string]*ControllerDescriptor {
	resultControllers := make(map[string]*ControllerDescriptor)
	for name, controllerDesc := range controllerDescriptors {
		if filterFunc(name) == expected {
			resultControllers[name] = controllerDesc
		}
	}
	return resultControllers
}
