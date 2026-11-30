// SPDX-License-Identifier: Apache-2.0

// Command controller runs the namespace-scoped WordPress application controller,
// or with --request-backup submits one scheduled backup request.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	api "github.com/bartlapp/bartl-wordpress/api/v1alpha1"
	"github.com/bartlapp/bartl-wordpress/internal/controller"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func main() {
	var metrics, health string
	var leader, request bool
	flag.StringVar(&metrics, "metrics-bind-address", "0", "Metrics address")
	flag.StringVar(&health, "health-probe-bind-address", ":8081", "Health address")
	flag.BoolVar(&leader, "leader-elect", true, "Elect one lifecycle owner")
	flag.BoolVar(&request, "request-backup", false, "Submit one scheduled backup request")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	ns := os.Getenv("POD_NAMESPACE")
	if ns == "" {
		must(fmt.Errorf("POD_NAMESPACE is required"))
	}
	scheme := runtime.NewScheme()
	must(clientgoscheme.AddToScheme(scheme))
	must(api.AddToScheme(scheme))
	cfg := ctrl.GetConfigOrDie()
	if request {
		c, err := client.New(cfg, client.Options{Scheme: scheme})
		must(err)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		must(requestBackup(ctx, c, ns, time.Now()))
		return
	}
	image := os.Getenv("WORKER_IMAGE")
	if image == "" {
		must(fmt.Errorf("WORKER_IMAGE is required"))
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme,
		Cache:                  cache.Options{DefaultNamespaces: map[string]cache.Config{ns: {}}},
		Metrics:                metricsserver.Options{BindAddress: metrics},
		HealthProbeBindAddress: health, LeaderElection: leader,
		LeaderElectionID: "wordpress.bartl.sh", LeaderElectionNamespace: ns})
	must(err)
	r := &controller.Reconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Scheme: scheme, Namespace: ns, Image: image}
	must(r.SetupWithManager(mgr))
	must(mgr.AddHealthzCheck("healthz", healthz.Ping))
	must(mgr.AddReadyzCheck("readyz", healthz.Ping))
	must(mgr.Start(ctrl.SetupSignalHandler()))
}

// requestBackup never replaces an unhandled request and yields to concurrent
// manual requests; the next scheduled run tries again.
func requestBackup(ctx context.Context, c client.Client, namespace string, now time.Time) error {
	a := &api.WordPressApplication{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "wordpress"}, a); err != nil {
		return err
	}
	if !a.DeletionTimestamp.IsZero() || a.Spec.Replicas == 0 {
		return nil
	}
	if q := a.Annotations[controller.BackupRequest]; q != "" && q != a.Status.LastHandledBackupRequest {
		return nil
	}
	base := a.DeepCopy()
	annotations := map[string]string{}
	for k, v := range a.Annotations {
		annotations[k] = v
	}
	annotations[controller.BackupRequest] = "scheduled-" + now.UTC().Format("20060102T150405.000000000Z")
	a.Annotations = annotations
	err := c.Patch(ctx, a, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	if apierrors.IsConflict(err) {
		return nil
	}
	return err
}

func must(err error) {
	if err != nil {
		ctrl.Log.Error(err, "controller cannot continue")
		os.Exit(1)
	}
}
