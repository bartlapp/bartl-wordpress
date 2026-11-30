// SPDX-License-Identifier: Apache-2.0

// Package controller owns lifecycle decisions for one WordPressApplication.
package controller

import (
	"context"
	"fmt"
	"time"

	api "github.com/bartlapp/bartl-wordpress/api/v1alpha1"
	"github.com/robfig/cron/v3"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const (
	// BackupRequest is the annotation an administrator or the schedule sets
	// to request one capture and publication.
	BackupRequest = "wordpress.bartl.sh/backup-request"
	finalizer     = "wordpress.bartl.sh/drain"
	appName       = "wordpress"
	requeue       = 3 * time.Second
)

var supportedVersions = map[string]bool{"7.0.8": true, "7.1.4": true}

// Reconciler drives native work through finite Jobs and one serving Deployment.
type Reconciler struct {
	client.Client
	Reader    client.Reader
	Scheme    *runtime.Scheme
	Namespace string
	Image     string
}

// observationError marks a failed API read: it blocks decisions but never
// becomes an operation failure.
type observationError struct{ error }

// SetupWithManager registers the controller.
func (r *Reconciler) SetupWithManager(m ctrl.Manager) error {
	changes := predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
			e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero() ||
			e.ObjectOld.GetAnnotations()[BackupRequest] != e.ObjectNew.GetAnnotations()[BackupRequest]
	}}
	return ctrl.NewControllerManagedBy(m).
		For(&api.WordPressApplication{}, builder.WithPredicates(changes)).
		Owns(&batchv1.Job{}).Owns(&appsv1.Deployment{}).
		Complete(r)
}

func condition(a *api.WordPressApplication, t string, s metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&a.Status.Conditions, metav1.Condition{Type: t, Status: s, Reason: reason, Message: msg, ObservedGeneration: a.Generation})
}

func (r *Reconciler) save(ctx context.Context, a *api.WordPressApplication) (ctrl.Result, error) {
	a.Status.ObservedGeneration = a.Generation
	return ctrl.Result{RequeueAfter: requeue}, r.Status().Update(ctx, a)
}

// fail reports a lifecycle failure. Whether it is sticky is decided by the
// caller; this only records the observation.
func (r *Reconciler) fail(ctx context.Context, a *api.WordPressApplication, reason string, e error) (ctrl.Result, error) {
	if apierrors.IsConflict(e) {
		return ctrl.Result{}, e
	}
	condition(a, "Ready", metav1.ConditionFalse, reason, e.Error())
	condition(a, "Failed", metav1.ConditionTrue, reason, e.Error())
	return r.save(ctx, a)
}

func validate(a *api.WordPressApplication) error {
	s := a.Spec
	switch {
	case a.Name != appName:
		return fmt.Errorf("only application %s is supported", appName)
	case !supportedVersions[s.Version]:
		return fmt.Errorf("unsupported version %q", s.Version)
	case s.Replicas != 0 && s.Replicas != 1:
		return fmt.Errorf("replicas must be zero or one")
	case s.Claim == "" || s.StagingClaim == "" || s.Claim == s.StagingClaim:
		return fmt.Errorf("distinct state and staging claims are required")
	case s.Identity.Installation == "" || s.Identity.Instance == "" || s.ConfigurationSecret == "":
		return fmt.Errorf("identity and configurationSecret are required")
	case s.Ingress.Enabled && s.Ingress.Host == "":
		return fmt.Errorf("ingress.host is required when ingress is enabled")
	case s.JobDeadlineSeconds < 0:
		return fmt.Errorf("jobDeadlineSeconds must not be negative")
	}
	if b := s.Backup; b != nil {
		if b.Repository == "" || b.ReaderSecret == "" || b.WriterSecret == "" || b.ReaderSecret == b.WriterSecret {
			return fmt.Errorf("backup needs a repository and distinct reader and writer secrets")
		}
		if b.Schedule != "" {
			if _, e := cron.ParseStandard(b.Schedule); e != nil {
				return fmt.Errorf("invalid backup schedule: %w", e)
			}
		}
		if b.TimeZone != "" {
			if _, e := time.LoadLocation(b.TimeZone); e != nil {
				return fmt.Errorf("invalid backup timeZone: %w", e)
			}
		}
	}
	return nil
}

// claimsPresent observes the administrator-owned claims. Secrets are not read:
// the worker validates its own inputs before any mutation.
func (r *Reconciler) claimsPresent(ctx context.Context, a *api.WordPressApplication) error {
	for _, name := range []string{a.Spec.Claim, a.Spec.StagingClaim} {
		p := &corev1.PersistentVolumeClaim{}
		if e := r.Reader.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: name}, p); e != nil {
			return e
		}
		if !p.DeletionTimestamp.IsZero() {
			return fmt.Errorf("claim %s is being deleted", name)
		}
	}
	return nil
}

// Reconcile is the single lifecycle owner for the application.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Namespace != r.Namespace {
		return ctrl.Result{}, nil
	}
	a := &api.WordPressApplication{}
	// A fresh API read is required to admit work. Observation loss leaves an
	// admitted server running and blocks new decisions.
	if e := r.Reader.Get(ctx, req.NamespacedName, a); e != nil {
		return ctrl.Result{}, client.IgnoreNotFound(e)
	}
	if a.DeletionTimestamp.IsZero() && !controllerutil.ContainsFinalizer(a, finalizer) {
		controllerutil.AddFinalizer(a, finalizer)
		return ctrl.Result{Requeue: true}, r.Update(ctx, a)
	}
	// Stop and removal always proceed, even with an invalid spec.
	if !a.DeletionTimestamp.IsZero() || a.Spec.Replicas == 0 {
		return r.stop(ctx, a)
	}
	// An invalid spec authorizes nothing new and leaves running workloads as
	// they are. It is not sticky: a corrected spec clears it.
	if e := validate(a); e != nil {
		return r.fail(ctx, a, "InvalidSpec", e)
	}
	if e := r.claimsPresent(ctx, a); e != nil {
		condition(a, "Ready", metav1.ConditionUnknown, "InputsUnavailable", e.Error())
		return r.save(ctx, a)
	}
	if e := r.network(ctx, a); e != nil {
		return ctrl.Result{}, e
	}
	if e := r.schedule(ctx, a); e != nil {
		return ctrl.Result{}, e
	}
	condition(a, "Stopped", metav1.ConditionFalse, "StartRequested", "Application start is requested")
	return r.lifecycle(ctx, a)
}
