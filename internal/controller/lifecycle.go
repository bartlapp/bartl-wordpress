// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"

	api "github.com/bartlapp/bartl-wordpress/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

func newID() (string, error) {
	var b [16]byte
	if _, e := rand.Read(b[:]); e != nil {
		return "", e
	}
	return hex.EncodeToString(b[:]), nil
}

func (r *Reconciler) begin(ctx context.Context, a *api.WordPressApplication, kind, request string) (ctrl.Result, error) {
	id, e := newID()
	if e != nil {
		return ctrl.Result{}, e
	}
	a.Status.Operation = &api.Operation{ID: id, Kind: kind, Phase: api.PhaseDraining, Version: a.Spec.Version,
		Claim: a.Spec.Claim, StagingClaim: a.Spec.StagingClaim, Request: request, Generation: a.Generation}
	if kind == api.KindPrepare {
		// Until this prepare reports success, no release is prepared on any
		// claim: an interrupted prepare must never be mistaken for a past one.
		a.Status.PreparedClaim, a.Status.PreparedVersion = "", ""
	}
	condition(a, "Ready", metav1.ConditionFalse, "Draining", "Waiting for application Pods to terminate before "+kind)
	return r.save(ctx, a)
}

// lifecycle decides the next step for a valid, started application.
func (r *Reconciler) lifecycle(ctx context.Context, a *api.WordPressApplication) (ctrl.Result, error) {
	o := a.Status.Operation
	if o != nil && o.Phase != api.PhaseSucceeded && o.Phase != api.PhaseFailed {
		return r.active(ctx, a)
	}
	if o != nil && o.Kind == api.KindPrepare && o.Phase == api.PhaseFailed && o.Claim == a.Spec.Claim {
		if o.Mutated {
			return r.fail(ctx, a, "MutationFailed", fmt.Errorf("prepare failed after changing owned state: %s; retry on an independent empty claim", o.Message))
		}
		if o.Generation == a.Generation {
			return r.fail(ctx, a, "PrepareFailed", fmt.Errorf("prepare failed without changing owned state: %s; correct the input to retry", o.Message))
		}
	}
	if a.Status.PreparedClaim != a.Spec.Claim || a.Status.PreparedVersion != a.Spec.Version {
		return r.begin(ctx, a, api.KindPrepare, "")
	}
	ready, e := r.serve(ctx, a)
	if e != nil {
		return ctrl.Result{}, e
	}
	if !ready {
		return r.save(ctx, a)
	}
	condition(a, "Failed", metav1.ConditionFalse, "Healthy", "No application lifecycle failure")
	return r.backupRequest(ctx, a)
}

// serve ensures the serving Deployment and reports native readiness.
func (r *Reconciler) serve(ctx context.Context, a *api.WordPressApplication) (bool, error) {
	if e := r.deployment(ctx, a, 1); e != nil {
		return false, e
	}
	ready, e := r.ready(ctx, a)
	if e != nil {
		return false, e
	}
	if ready {
		condition(a, "Ready", metav1.ConditionTrue, "NativeReady", "WordPress and MariaDB are ready")
	} else {
		condition(a, "Ready", metav1.ConditionFalse, "Starting", "Waiting for native readiness")
	}
	return ready, nil
}

func (r *Reconciler) backupRequest(ctx context.Context, a *api.WordPressApplication) (ctrl.Result, error) {
	request := a.Annotations[BackupRequest]
	if request == "" || request == a.Status.LastHandledBackupRequest {
		return r.save(ctx, a)
	}
	if a.Spec.Backup == nil {
		a.Status.LastHandledBackupRequest = request
		condition(a, "BackupFailed", metav1.ConditionTrue, "NotConfigured", "Backup request rejected: no backup repository configured")
		return r.save(ctx, a)
	}
	// A protected capture from a failed publication is published again rather
	// than replaced by a new capture.
	if o := a.Status.Operation; o != nil && o.Kind == api.KindPublish && o.Phase == api.PhaseFailed {
		*o = api.Operation{ID: o.ID, Kind: api.KindPublish, Phase: api.PhasePublishing, Version: o.Version,
			Claim: o.Claim, StagingClaim: o.StagingClaim, Request: request, Generation: a.Generation}
		return r.save(ctx, a)
	}
	return r.begin(ctx, a, api.KindCapture, request)
}

// active advances the current finite operation.
func (r *Reconciler) active(ctx context.Context, a *api.WordPressApplication) (ctrl.Result, error) {
	o := a.Status.Operation
	if o.Kind == api.KindPublish {
		// Publication only reads the protected capture. It never blocks or
		// drains the service; claim and version changes wait for it.
		if o.Claim != a.Spec.Claim || o.StagingClaim != a.Spec.StagingClaim || o.Version != a.Spec.Version {
			condition(a, "BackupFailed", metav1.ConditionTrue, "PendingPublication", "Finish publication before changing claims or version")
		}
		if a.Status.PreparedClaim == o.Claim && a.Status.PreparedVersion == o.Version {
			if _, e := r.serve(ctx, a); e != nil {
				return ctrl.Result{}, e
			}
		}
		return r.run(ctx, a)
	}
	if o.Generation != a.Generation {
		return r.interrupt(ctx, a, "Operating intent changed during "+o.Kind)
	}
	if o.Phase == api.PhaseDraining {
		done, e := r.drain(ctx, a, false)
		if e != nil {
			return ctrl.Result{}, e
		}
		if !done {
			return ctrl.Result{RequeueAfter: requeue}, nil
		}
		o.Phase = api.PhaseRunning
		return r.save(ctx, a)
	}
	return r.run(ctx, a)
}

// interrupt cancels finite work after an intent change. A capture interruption
// is a failed backup; a prepare interruption is resolved by the next prepare,
// which observes any mutation marker the cancelled Job left behind.
func (r *Reconciler) interrupt(ctx context.Context, a *api.WordPressApplication, reason string) (ctrl.Result, error) {
	done, e := r.drain(ctx, a, true)
	if e != nil {
		return ctrl.Result{}, e
	}
	if !done {
		return ctrl.Result{RequeueAfter: requeue}, nil
	}
	o := a.Status.Operation
	o.Phase, o.Message = api.PhaseFailed, reason
	if o.Kind == api.KindCapture {
		r.recordBackup(a, false, "", reason)
	}
	return r.save(ctx, a)
}

func (r *Reconciler) recordBackup(a *api.WordPressApplication, ok bool, snapshot, msg string) {
	o := a.Status.Operation
	a.Status.LastHandledBackupRequest = o.Request
	a.Status.Backup = &api.BackupResult{Request: o.Request, Operation: o.ID, Snapshot: snapshot, Success: ok, Message: msg, CompletedAt: metav1.Now()}
	if ok {
		condition(a, "BackupFailed", metav1.ConditionFalse, "Published", "Complete recovery point verified in the repository")
	} else {
		condition(a, "BackupFailed", metav1.ConditionTrue, "BackupFailed", msg)
	}
}
