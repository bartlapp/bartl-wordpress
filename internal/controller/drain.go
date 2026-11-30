// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"fmt"

	api "github.com/bartlapp/bartl-wordpress/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func (r *Reconciler) ready(ctx context.Context, a *api.WordPressApplication) (bool, error) {
	d := &appsv1.Deployment{}
	if e := r.Reader.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: appName}, d); e != nil {
		return false, e
	}
	if !metav1.IsControlledBy(d, a) {
		return false, fmt.Errorf("foreign serving Deployment")
	}
	return d.Status.ObservedGeneration >= d.Generation && d.Status.ReadyReplicas == 1 && d.Status.UpdatedReplicas == 1, nil
}

// drain scales serving to zero and waits for actual Pods, including terminating
// ones. With all, it also cancels owned Jobs. Unknown Pods mounting either claim
// block mutation instead of being ignored.
func (r *Reconciler) drain(ctx context.Context, a *api.WordPressApplication, all bool) (bool, error) {
	if e := r.deployment(ctx, a, 0); e != nil {
		return false, e
	}
	if all {
		jobs := &batchv1.JobList{}
		if e := r.Reader.List(ctx, jobs, client.InNamespace(a.Namespace)); e != nil {
			return false, e
		}
		found := false
		for i := range jobs.Items {
			if metav1.IsControlledBy(&jobs.Items[i], a) {
				found = true
				if e := r.deleteOwned(ctx, a, &jobs.Items[i]); e != nil {
					return false, e
				}
			}
		}
		if found {
			return false, nil
		}
	}
	pods := &corev1.PodList{}
	if e := r.Reader.List(ctx, pods, client.InNamespace(a.Namespace)); e != nil {
		return false, e
	}
	for i := range pods.Items {
		busy, e := r.blocks(a, &pods.Items[i], all)
		if busy || e != nil {
			return false, e
		}
	}
	return true, nil
}

func (r *Reconciler) blocks(a *api.WordPressApplication, p *corev1.Pod, all bool) (bool, error) {
	mounts := false
	for _, v := range p.Spec.Volumes {
		if c := v.PersistentVolumeClaim; c != nil && (c.ClaimName == a.Spec.Claim || c.ClaimName == a.Spec.StagingClaim) {
			mounts = true
		}
	}
	owned := p.Labels[ownerLabel] == string(a.UID)
	app := owned && p.Labels[roleLabel] == "app"
	if !mounts && !owned {
		return false, nil
	}
	if !p.DeletionTimestamp.IsZero() {
		return true, nil
	}
	if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
		return false, nil
	}
	if app || (all && owned) {
		return true, nil
	}
	if owned && p.Labels[roleLabel] == api.KindPublish {
		// Publication reads staging only and may continue beside other work.
		return false, nil
	}
	return true, fmt.Errorf("pod %s still uses protected state; no mutation authorized", p.Name)
}

// stop always wins: it suspends scheduling, cancels Jobs and waits until no
// owned Pod runs. Interrupted finite work is recorded, never resumed.
func (r *Reconciler) stop(ctx context.Context, a *api.WordPressApplication) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(a, finalizer) {
		return ctrl.Result{}, nil
	}
	condition(a, "Stopped", metav1.ConditionFalse, "Draining", "Stop is not yet confirmed")
	c := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: appName + "-backup", Namespace: a.Namespace}}
	if e := r.deleteOwned(ctx, a, c); e != nil {
		return ctrl.Result{}, e
	}
	done, e := r.drain(ctx, a, true)
	if e != nil {
		return ctrl.Result{}, e
	}
	if !done {
		condition(a, "Ready", metav1.ConditionFalse, "Stopping", "Waiting for application and operation Pods to terminate")
		return r.save(ctx, a)
	}
	if e = r.Reader.Get(ctx, client.ObjectKeyFromObject(c), c); e == nil {
		condition(a, "Ready", metav1.ConditionFalse, "Stopping", "Waiting for the backup schedule to be removed")
		return r.save(ctx, a)
	} else if !apierrors.IsNotFound(e) {
		return ctrl.Result{}, e
	}
	if o := a.Status.Operation; o != nil && o.Phase != api.PhaseSucceeded && o.Phase != api.PhaseFailed {
		o.Phase, o.Message = api.PhaseFailed, "Operation interrupted by stop"
		if o.Kind != api.KindPrepare {
			r.recordBackup(a, false, "", o.Message)
		}
	}
	condition(a, "Ready", metav1.ConditionFalse, "Stopped", "All application and operation Pods have terminated")
	condition(a, "Stopped", metav1.ConditionTrue, "Drained", "All application and operation Pods have terminated; claims and Secrets retained")
	if !a.DeletionTimestamp.IsZero() {
		controllerutil.RemoveFinalizer(a, finalizer)
		return ctrl.Result{}, r.Update(ctx, a)
	}
	return r.save(ctx, a)
}
