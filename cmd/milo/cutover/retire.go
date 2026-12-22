package cutover

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infracluster "go.miloapis.com/milo/internal/infra-cluster"
	infrav1alpha1 "go.miloapis.com/milo/pkg/apis/infrastructure/v1alpha1"
	"go.miloapis.com/milo/pkg/storage/migration"
)

func newRetireCommand() *cobra.Command {
	infraCluster := infracluster.Options{KubeconfigFile: "-"}
	var storageMigration string
	var metrics metricsFlags
	metricsPort := 6443
	cmd := &cobra.Command{
		Use:   "retire",
		Short: "Delete a StorageMigration that no API server follows anymore",
		Long: "Deletes the StorageMigration once no API server follows it. A server started with --storage-migration can't start without its StorageMigration, " +
			"so the cutover adds a finalizer that keeps it, and retire removes that finalizer. " +
			"Retire reads the metrics of every pod of the source and destination Deployments, and refuses while any of them follows the StorageMigration or doesn't answer. " +
			"Servers in other Deployments aren't checked. Run it after rolling the servers out without --storage-migration.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			namespace, name, ok := strings.Cut(storageMigration, "/")
			if !ok || namespace == "" || name == "" {
				return errors.New("--storage-migration as <namespace>/<name> is required")
			}
			metricsClient, err := metrics.client()
			if err != nil {
				return err
			}
			config, err := infraCluster.GetClient()
			if err != nil {
				return err
			}
			scheme := runtime.NewScheme()
			if err := errors.Join(clientgoscheme.AddToScheme(scheme), infrav1alpha1.AddToScheme(scheme)); err != nil {
				return err
			}
			c, err := client.New(config, client.Options{Scheme: scheme})
			if err != nil {
				return err
			}
			done, err := migration.Retire(cmd.Context(), c, migration.NewPodServers(c, metricsPort, metricsClient),
				types.NamespacedName{Namespace: namespace, Name: name})
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), done)
			return nil
		},
	}
	infraCluster.AddFlags(cmd.Flags())
	cmd.Flags().StringVar(&storageMigration, "storage-migration", "", "The StorageMigration to delete, as <namespace>/<name>, in the infrastructure cluster.")
	cmd.Flags().IntVar(&metricsPort, "metrics-port", metricsPort, "The API servers' secure port, where each pod serves /metrics.")
	metrics.add(cmd.Flags())
	return cmd
}
