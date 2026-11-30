// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	api "github.com/bartlapp/bartl-wordpress/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// workerResult is the completion record a worker writes to its termination log.
type workerResult struct {
	Installation string `json:"installation"`
	Instance     string `json:"instance"`
	Operation    string `json:"operation"`
	Command      string `json:"command"`
	Success      bool   `json:"success"`
	Version      string `json:"version"`
	Message      string `json:"message"`
	Snapshot     string `json:"snapshot"`
	Capture      string `json:"capture"`
	Mutated      bool   `json:"mutated"`
}

// errNoResult marks a Job that ended without a valid completion record.
var errNoResult = errors.New("worker ended without a valid completion record")

// run creates the operation's Job once and consumes its bound result.
func (r *Reconciler) run(ctx context.Context, a *api.WordPressApplication) (ctrl.Result, error) {
	o := a.Status.Operation
	j, e := r.job(ctx, a)
	if e != nil {
		var unavailable observationError
		if errors.As(e, &unavailable) {
			return ctrl.Result{}, e
		}
		return r.complete(ctx, a, nil, e)
	}
	if !o.JobCreated {
		o.JobCreated, o.JobUID = true, string(j.UID)
		return r.save(ctx, a)
	}
	res, e := r.result(ctx, a, j)
	if e != nil {
		var unavailable observationError
		if errors.As(e, &unavailable) {
			return ctrl.Result{}, e
		}
		return r.complete(ctx, a, res, e)
	}
	if res == nil {
		return ctrl.Result{RequeueAfter: requeue}, nil
	}
	return r.complete(ctx, a, res, nil)
}

// complete applies a finished operation. Failure handling depends on the kind:
// only a prepare that reports mutation becomes sticky.
func (r *Reconciler) complete(ctx context.Context, a *api.WordPressApplication, res *workerResult, failure error) (ctrl.Result, error) {
	o := a.Status.Operation
	if failure != nil {
		o.Phase, o.Message = api.PhaseFailed, failure.Error()
		o.Mutated = res != nil && res.Mutated
		if o.Kind != api.KindPrepare {
			r.recordBackup(a, false, "", failure.Error())
		}
		return r.save(ctx, a)
	}
	o.Message = res.Message
	switch o.Kind {
	case api.KindPrepare:
		a.Status.PreparedVersion, a.Status.PreparedClaim = o.Version, o.Claim
		o.Phase = api.PhaseSucceeded
		condition(a, "Failed", metav1.ConditionFalse, "Prepared", "Native startup procedure completed")
	case api.KindCapture:
		o.Kind, o.Phase, o.JobCreated, o.JobUID = api.KindPublish, api.PhasePublishing, false, ""
		condition(a, "Ready", metav1.ConditionFalse, "Captured", "Consistent capture completed; resuming service while publishing")
	case api.KindPublish:
		o.Phase = api.PhaseSucceeded
		r.recordBackup(a, true, res.Snapshot, res.Message)
	default:
		return ctrl.Result{}, fmt.Errorf("unknown operation kind %q", o.Kind)
	}
	return r.save(ctx, a)
}

// result reads the completion record from the Job's Pod and binds it to the
// current installation, operation, command and release.
func (r *Reconciler) result(ctx context.Context, a *api.WordPressApplication, j *batchv1.Job) (*workerResult, error) {
	pods := &corev1.PodList{}
	if e := r.Reader.List(ctx, pods, client.InNamespace(a.Namespace)); e != nil {
		return nil, observationError{e}
	}
	o := a.Status.Operation
	for i := range pods.Items {
		p := &pods.Items[i]
		if !metav1.IsControlledBy(p, j) {
			continue
		}
		for _, s := range p.Status.ContainerStatuses {
			if s.Name != appName || s.State.Terminated == nil {
				continue
			}
			t := s.State.Terminated
			var out workerResult
			if e := json.Unmarshal([]byte(t.Message), &out); e != nil {
				return nil, errNoResult
			}
			if out.Operation != o.ID || out.Installation != a.Spec.Identity.Installation ||
				out.Instance != a.Spec.Identity.Instance || out.Command != o.Kind || out.Version != o.Version {
				return nil, errors.New("worker result identity mismatch")
			}
			if t.ExitCode != 0 || !out.Success {
				return &out, fmt.Errorf("%s failed: %s", o.Kind, out.Message)
			}
			if o.Kind == api.KindCapture && out.Capture != o.ID {
				return nil, errors.New("capture result is not bound to the current operation")
			}
			return &out, nil
		}
	}
	for _, c := range j.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return nil, fmt.Errorf("%w: %s", errNoResult, c.Reason)
		}
	}
	if j.Status.Succeeded > 0 {
		return nil, errors.New("worker completion Pod disappeared; refusing unverified success")
	}
	return nil, nil
}

// job returns the operation's Job, creating it exactly once. A vanished Job
// is never replayed blindly.
func (r *Reconciler) job(ctx context.Context, a *api.WordPressApplication) (*batchv1.Job, error) {
	o := a.Status.Operation
	j := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: jobName(o), Namespace: a.Namespace}}
	err := r.Reader.Get(ctx, client.ObjectKeyFromObject(j), j)
	if err == nil {
		if !metav1.IsControlledBy(j, a) {
			return nil, fmt.Errorf("refusing foreign Job %s", j.Name)
		}
		if o.JobCreated && string(j.UID) != o.JobUID {
			return nil, errors.New("operation Job identity changed; refusing stale or replayed completion")
		}
		return j, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, observationError{err}
	}
	if o.JobCreated {
		return nil, errors.New("operation Job disappeared; refusing blind replay")
	}
	r.buildJob(a, j)
	if err = r.Create(ctx, j); err != nil {
		return nil, observationError{err}
	}
	return j, nil
}
