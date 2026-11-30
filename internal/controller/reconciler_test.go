// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"encoding/json"
	"testing"

	api "github.com/bartlapp/bartl-wordpress/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const ns = "wordpress"

type harness struct {
	t *testing.T
	r *Reconciler
	c client.Client
}

func newHarness(t *testing.T, mutate func(*api.WordPressApplication)) *harness {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	a := &api.WordPressApplication{ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: ns, UID: types.UID("app-uid"), Generation: 1, Finalizers: []string{finalizer}},
		Spec: api.WordPressApplicationSpec{Identity: api.Identity{Installation: "inst", Instance: "wp"}, Version: "7.1.4", Replicas: 1,
			Claim: "state", StagingClaim: "staging", ConfigurationSecret: "config",
			Backup: &api.BackupSpec{Repository: "rest:https://backup/wp/", ReaderSecret: "reader", WriterSecret: "writer"}}}
	if mutate != nil {
		mutate(a)
	}
	pvc := func(n string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: n, Namespace: ns}}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.WordPressApplication{}).
		WithObjects(a, pvc("state"), pvc("staging")).
		// Like the API server, assign a unique UID to every created object so
		// ownership checks distinguish Jobs.
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			if o.GetUID() == "" {
				o.SetUID(uuid.NewUUID())
			}
			return c.Create(ctx, o, opts...)
		}}).Build()
	return &harness{t: t, c: c, r: &Reconciler{Client: c, Reader: c, Scheme: scheme, Namespace: ns, Image: "registry.example/wordpress@sha256:0"}}
}

func (h *harness) reconcile() {
	h.t.Helper()
	if _, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: appName}}); err != nil {
		h.t.Fatalf("reconcile: %v", err)
	}
}

func (h *harness) app() *api.WordPressApplication {
	h.t.Helper()
	a := &api.WordPressApplication{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: appName}, a); err != nil {
		h.t.Fatal(err)
	}
	return a
}

func (h *harness) update(fn func(*api.WordPressApplication)) {
	h.t.Helper()
	a := h.app()
	fn(a)
	a.Generation++
	if err := h.c.Update(context.Background(), a); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) setStatus(fn func(*api.WordPressApplication)) {
	h.t.Helper()
	a := h.app()
	fn(a)
	if err := h.c.Status().Update(context.Background(), a); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) cond(t string) *metav1.Condition {
	return meta.FindStatusCondition(h.app().Status.Conditions, t)
}

func (h *harness) replicas() int32 {
	d := &appsv1.Deployment{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: appName}, d); err != nil {
		return -1
	}
	return *d.Spec.Replicas
}

// finishJob simulates the worker writing its completion record.
func (h *harness) finishJob(res workerResult, exit int32) {
	h.t.Helper()
	a := h.app()
	o := a.Status.Operation
	j := &batchv1.Job{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: jobName(o)}, j); err != nil {
		h.t.Fatalf("job for %s: %v", o.Kind, err)
	}
	res.Installation, res.Instance, res.Operation, res.Command, res.Version = "inst", "wp", o.ID, o.Kind, o.Version
	msg, _ := json.Marshal(res)
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: j.Name + "-pod", Namespace: ns,
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: j.Name, UID: j.UID, Controller: ptr(true)}}},
		Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{Name: appName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exit, Message: string(msg)}}}}}}
	if exit != 0 {
		p.Status.Phase = corev1.PodFailed
	}
	if err := h.c.Create(context.Background(), p); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) markServingReady() {
	d := &appsv1.Deployment{}
	_ = h.c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: appName}, d)
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, ReadyReplicas: 1, UpdatedReplicas: 1}
	_ = h.c.Status().Update(context.Background(), d)
}

// prepared brings the application to a served, prepared state.
func prepared(t *testing.T) *harness {
	h := newHarness(t, nil)
	h.reconcile() // begin prepare
	h.reconcile() // drained
	h.reconcile() // create Job
	h.reconcile() // record Job
	h.finishJob(workerResult{Success: true}, 0)
	h.reconcile() // prepare succeeded
	h.reconcile() // serving deployment
	h.markServingReady()
	h.reconcile()
	if c := h.cond("Ready"); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("not ready after prepare: %+v", c)
	}
	return h
}

func TestInvalidSpecDoesNotTouchServingAndClearsWhenFixed(t *testing.T) {
	h := prepared(t)
	h.update(func(a *api.WordPressApplication) { a.Spec.Backup.Schedule = "not a cron" })
	h.reconcile()
	if c := h.cond("Failed"); c == nil || c.Reason != "InvalidSpec" {
		t.Fatalf("expected InvalidSpec, got %+v", c)
	}
	if h.replicas() != 1 {
		t.Fatal("invalid spec drained a healthy application")
	}
	h.update(func(a *api.WordPressApplication) { a.Spec.Backup.Schedule = "0 2 * * *" })
	h.reconcile()
	h.markServingReady()
	h.reconcile()
	if c := h.cond("Failed"); c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("corrected spec did not clear failure: %+v", c)
	}
}

func startCapture(t *testing.T) *harness {
	h := prepared(t)
	h.update(func(a *api.WordPressApplication) {
		a.Annotations = map[string]string{BackupRequest: "r1"}
		a.Generation--
	})
	h.reconcile() // begin capture
	if o := h.app().Status.Operation; o == nil || o.Kind != api.KindCapture {
		t.Fatalf("capture not started: %+v", o)
	}
	return h
}

func TestCaptureInterruptedBySpecChangeResumesService(t *testing.T) {
	h := startCapture(t)
	h.reconcile() // drained
	h.update(func(a *api.WordPressApplication) { a.Spec.JobDeadlineSeconds = 600 })
	for i := 0; i < 4; i++ {
		h.reconcile()
	}
	a := h.app()
	if a.Status.Backup == nil || a.Status.Backup.Success {
		t.Fatalf("interrupted capture not reported as failed backup: %+v", a.Status.Backup)
	}
	if h.replicas() != 1 {
		t.Fatal("service did not resume after interrupted capture")
	}
	if c := h.cond("Failed"); c != nil && c.Status == metav1.ConditionTrue {
		t.Fatalf("interrupted capture made the target fail: %+v", c)
	}
}

func TestFailedCaptureResumesServiceAndReportsBackupFailure(t *testing.T) {
	h := startCapture(t)
	h.reconcile() // drained
	h.reconcile() // create Job
	h.reconcile() // record Job
	h.finishJob(workerResult{Success: false, Message: "staging full"}, 1)
	h.reconcile()
	h.reconcile()
	if c := h.cond("BackupFailed"); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("expected BackupFailed: %+v", c)
	}
	if h.replicas() != 1 {
		t.Fatal("failed capture kept the service stopped")
	}
}

func TestStopDuringCaptureWinsAndRestartServesWithoutPrepare(t *testing.T) {
	h := startCapture(t)
	h.update(func(a *api.WordPressApplication) { a.Spec.Replicas = 0 })
	for i := 0; i < 4; i++ {
		h.reconcile()
	}
	if c := h.cond("Stopped"); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("stop not confirmed: %+v", c)
	}
	h.update(func(a *api.WordPressApplication) { a.Spec.Replicas = 1 })
	h.reconcile()
	if o := h.app().Status.Operation; o.Kind == api.KindPrepare && o.Phase != api.PhaseSucceeded {
		t.Fatal("restart after interrupted capture required a new prepare")
	}
	if h.replicas() != 1 {
		t.Fatal("restart did not serve existing state")
	}
}

func failPrepare(t *testing.T, mutated bool) *harness {
	h := newHarness(t, nil)
	h.reconcile()
	h.reconcile()
	h.reconcile()
	h.reconcile()
	h.finishJob(workerResult{Success: false, Message: "boom", Mutated: mutated}, 1)
	h.reconcile()
	h.reconcile()
	return h
}

func TestUnmutatedPrepareFailureRetriesAfterSpecChange(t *testing.T) {
	h := failPrepare(t, false)
	if c := h.cond("Failed"); c == nil || c.Reason != "PrepareFailed" {
		t.Fatalf("expected PrepareFailed, got %+v", c)
	}
	h.update(func(a *api.WordPressApplication) { a.Spec.ConfigurationSecret = "config-fixed" })
	h.reconcile()
	if o := h.app().Status.Operation; o.Kind != api.KindPrepare || o.Phase != api.PhaseDraining {
		t.Fatalf("corrected input did not start a new prepare: %+v", o)
	}
}

func TestMutatedPrepareFailureStaysStoppedUntilNewClaim(t *testing.T) {
	h := failPrepare(t, true)
	h.update(func(a *api.WordPressApplication) { a.Spec.ConfigurationSecret = "config-fixed" })
	h.reconcile()
	if c := h.cond("Failed"); c == nil || c.Reason != "MutationFailed" {
		t.Fatalf("mutated failure was retried on the same claim: %+v", c)
	}
	if h.replicas() > 0 {
		t.Fatal("failed target is serving")
	}
	_ = h.c.Create(context.Background(), &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "state-2", Namespace: ns}})
	h.update(func(a *api.WordPressApplication) { a.Spec.Claim = "state-2" })
	h.reconcile()
	if o := h.app().Status.Operation; o.Kind != api.KindPrepare || o.Claim != "state-2" {
		t.Fatalf("new claim did not start prepare: %+v", o)
	}
}

func TestBackupRequestWithoutRepositoryIsRejected(t *testing.T) {
	h := prepared(t)
	h.update(func(a *api.WordPressApplication) {
		a.Spec.Backup = nil
		a.Annotations = map[string]string{BackupRequest: "r1"}
	})
	h.reconcile()
	h.markServingReady()
	h.reconcile()
	if c := h.cond("BackupFailed"); c == nil || c.Reason != "NotConfigured" {
		t.Fatalf("expected NotConfigured: %+v", c)
	}
}

func TestServingPodNeverReceivesBackupCredentials(t *testing.T) {
	h := newHarness(t, nil)
	p := h.r.pod(h.app(), "serve")
	for _, v := range p.Volumes {
		if v.Secret != nil && (v.Secret.SecretName == "reader" || v.Secret.SecretName == "writer") {
			t.Fatal("serving Pod mounts backup credentials")
		}
	}
	pub := h.r.pod(h.app(), api.KindPublish)
	for _, v := range pub.Volumes {
		if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == "state" {
			t.Fatal("publish mounts owned state")
		}
	}
}

func TestScheduleUsesRestrictedRequester(t *testing.T) {
	h := newHarness(t, func(a *api.WordPressApplication) { a.Spec.Backup.Schedule = "0 2 * * *" })
	h.reconcile()
	h.reconcile()
	c := &batchv1.CronJob{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: appName + "-backup"}, c); err != nil {
		t.Fatal(err)
	}
	if sa := c.Spec.JobTemplate.Spec.Template.Spec.ServiceAccountName; sa != requesterAccount {
		t.Fatalf("schedule runs as %q", sa)
	}
}

func TestJobsAreBounded(t *testing.T) {
	h := newHarness(t, nil)
	h.reconcile()
	h.reconcile()
	h.reconcile()
	j := &batchv1.JobList{}
	_ = h.c.List(context.Background(), j)
	if len(j.Items) != 1 || j.Items[0].Spec.ActiveDeadlineSeconds == nil {
		t.Fatalf("prepare Job missing or unbounded: %+v", j.Items)
	}
}

func TestServingUsesPreparedReleaseNotUnpreparedIntent(t *testing.T) {
	h := prepared(t)
	h.update(func(a *api.WordPressApplication) { a.Spec.Version = "7.0.8" })
	a := h.app()
	p := h.r.pod(a, "serve")
	for _, e := range p.Containers[0].Env {
		if e.Name == "VERSION" && e.Value != "7.1.4" {
			t.Fatalf("serving Pod rendered unprepared version %s", e.Value)
		}
	}
}

func TestBeginPrepareClearsPreparedRelease(t *testing.T) {
	h := prepared(t)
	h.update(func(a *api.WordPressApplication) { a.Spec.Version = "7.0.8" })
	h.reconcile()
	a := h.app()
	if a.Status.Operation.Kind != api.KindPrepare || a.Status.PreparedVersion != "" {
		t.Fatalf("prepare began without clearing prepared release: %+v %q", a.Status.Operation, a.Status.PreparedVersion)
	}
}

func TestServingAcceptsOnlyConfiguredSourceNamespaces(t *testing.T) {
	h := newHarness(t, func(a *api.WordPressApplication) { a.Spec.Ingress.SourceNamespaces = []string{"traefik"} })
	h.reconcile()
	h.reconcile()
	p := &networkingv1.NetworkPolicy{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: appName + "-app"}, p); err != nil {
		t.Fatal(err)
	}
	from := p.Spec.Ingress[0].From
	if len(from) != 1 || from[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "traefik" {
		t.Fatalf("unexpected ingress sources %+v", from)
	}
}
