// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	api "github.com/bartlapp/bartl-wordpress/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	ownerLabel         = "wordpress.bartl.sh/owner"
	roleLabel          = "wordpress.bartl.sh/role"
	httpPort           = 8080
	defaultJobDeadline = int64(6 * 60 * 60)
	workerAccount      = "wordpress-worker"
	requesterAccount   = "wordpress-requester"
)

func ptr[T any](v T) *T { return &v }

func digest(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:])[:16] }

func labels(a *api.WordPressApplication, role string) map[string]string {
	return map[string]string{"app.kubernetes.io/name": appName, ownerLabel: string(a.UID), roleLabel: role}
}

// owned creates or updates an object the application controls and refuses to
// adopt anything it does not.
func (r *Reconciler) owned(ctx context.Context, a *api.WordPressApplication, o client.Object, mutate func() error) error {
	key := client.ObjectKeyFromObject(o)
	if err := r.Reader.Get(ctx, key, o); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
	} else if !metav1.IsControlledBy(o, a) {
		return fmt.Errorf("refusing foreign %T %s", o, key)
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, o, func() error {
		if o.GetResourceVersion() != "" && !metav1.IsControlledBy(o, a) {
			return fmt.Errorf("foreign object %s", key)
		}
		if err := controllerutil.SetControllerReference(a, o, r.Scheme); err != nil {
			return err
		}
		return mutate()
	})
	return err
}

func (r *Reconciler) deleteOwned(ctx context.Context, a *api.WordPressApplication, o client.Object) error {
	if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(o), o); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(o, a) {
		return fmt.Errorf("refusing foreign %T %s", o, o.GetName())
	}
	if !o.GetDeletionTimestamp().IsZero() {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, o, client.PropagationPolicy(metav1.DeletePropagationForeground)))
}

func secretVolume(name, secret string, optional bool) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secret, Optional: ptr(optional)}}}
}

func claimVolume(name, claim string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim}}}
}

// pod builds the worker Pod for a command. Each command receives only the
// volumes and credentials it needs: serve never sees backup credentials,
// capture has no backup access, publish never mounts owned state.
func (r *Reconciler) pod(a *api.WordPressApplication, command string) corev1.PodSpec {
	// Serving always uses the prepared release and claim, so an intent change
	// that is not yet prepared never reaches the running Pod.
	version, claim, op := a.Spec.Version, a.Spec.Claim, ""
	if command == "serve" && a.Status.PreparedVersion != "" {
		version, claim = a.Status.PreparedVersion, a.Status.PreparedClaim
	}
	if o := a.Status.Operation; o != nil && command != "serve" {
		version, claim, op = o.Version, o.Claim, o.ID
	}
	env := []corev1.EnvVar{{Name: "VERSION", Value: version}, {Name: "INSTALLATION_ID", Value: a.Spec.Identity.Installation},
		{Name: "INSTANCE_ID", Value: a.Spec.Identity.Instance}, {Name: "OPERATION_ID", Value: op}}
	volumes := []corev1.Volume{{Name: "runtime", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}},
		{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
	mounts := []corev1.VolumeMount{{Name: "runtime", MountPath: "/run/bartl"}, {Name: "tmp", MountPath: "/tmp"}}
	if command != api.KindPublish {
		volumes = append(volumes, claimVolume("state", claim), secretVolume("configuration", a.Spec.ConfigurationSecret, false))
		mounts = append(mounts, corev1.VolumeMount{Name: "state", MountPath: "/data"}, corev1.VolumeMount{Name: "configuration", MountPath: "/configuration", ReadOnly: true})
	}
	if command == api.KindCapture || command == api.KindPublish {
		volumes = append(volumes, claimVolume("staging", a.Spec.StagingClaim))
		mounts = append(mounts, corev1.VolumeMount{Name: "staging", MountPath: "/staging"})
	}
	if command == api.KindCapture {
		env = append(env, corev1.EnvVar{Name: "SOURCE_STOPPED", Value: "true"})
	}
	if command == api.KindPrepare && a.Spec.BootstrapSecret != "" {
		volumes = append(volumes, secretVolume("bootstrap", a.Spec.BootstrapSecret, true))
		mounts = append(mounts, corev1.VolumeMount{Name: "bootstrap", MountPath: "/bootstrap", ReadOnly: true})
	}
	if b := a.Spec.Backup; b != nil && (command == api.KindPrepare || command == api.KindPublish) {
		secret := b.ReaderSecret
		if command == api.KindPublish {
			secret = b.WriterSecret
		}
		volumes = append(volumes, secretVolume("backup", secret, false))
		mounts = append(mounts, corev1.VolumeMount{Name: "backup", MountPath: "/backup", ReadOnly: true})
		env = append(env, corev1.EnvVar{Name: "RESTIC_REPOSITORY", Value: b.Repository}, corev1.EnvVar{Name: "RESTIC_PASSWORD_FILE", Value: "/backup/password"})
		for name, key := range map[string]string{"RESTIC_REST_USERNAME": "username", "RESTIC_REST_PASSWORD": "restPassword"} {
			env = append(env, corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: key}}})
		}
	}
	c := corev1.Container{Name: appName, Image: r.Image, ImagePullPolicy: corev1.PullIfNotPresent,
		Command: []string{"/usr/local/bin/wordpress-worker", command}, Env: env, VolumeMounts: mounts,
		SecurityContext:          &corev1.SecurityContext{AllowPrivilegeEscalation: ptr(false), ReadOnlyRootFilesystem: ptr(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
		TerminationMessagePath:   "/dev/termination-log",
		TerminationMessagePolicy: corev1.TerminationMessageReadFile}
	if command == "serve" {
		c.Ports = []corev1.ContainerPort{{Name: "http", ContainerPort: httpPort}}
		probe := corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/?rest_route=/", Port: intstr.FromInt32(httpPort)}}
		c.ReadinessProbe = &corev1.Probe{ProbeHandler: probe, PeriodSeconds: 5, TimeoutSeconds: 3, FailureThreshold: 3}
		c.StartupProbe = &corev1.Probe{ProbeHandler: probe, PeriodSeconds: 3, TimeoutSeconds: 3, FailureThreshold: 100}
	}
	return corev1.PodSpec{ServiceAccountName: workerAccount, AutomountServiceAccountToken: ptr(false), RestartPolicy: corev1.RestartPolicyNever,
		TerminationGracePeriodSeconds: ptr(int64(120)),
		SecurityContext: &corev1.PodSecurityContext{RunAsUser: ptr(int64(1000)), RunAsGroup: ptr(int64(1000)), RunAsNonRoot: ptr(true),
			FSGroup: ptr(int64(1000)), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		Containers: []corev1.Container{c}, Volumes: volumes}
}

func (r *Reconciler) deployment(ctx context.Context, a *api.WordPressApplication, n int32) error {
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: a.Namespace}}
	return r.owned(ctx, a, d, func() error {
		p := r.pod(a, "serve")
		p.RestartPolicy = corev1.RestartPolicyAlways
		d.Spec = appsv1.DeploymentSpec{Replicas: &n, Selector: &metav1.LabelSelector{MatchLabels: labels(a, "app")},
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels(a, "app")}, Spec: p}}
		return nil
	})
}

func jobName(o *api.Operation) string {
	return appName + "-" + o.Kind + "-" + digest(o.ID+o.Phase+o.Request)
}

func (r *Reconciler) buildJob(a *api.WordPressApplication, j *batchv1.Job) {
	o := a.Status.Operation
	deadline := a.Spec.JobDeadlineSeconds
	if deadline == 0 {
		deadline = defaultJobDeadline
	}
	j.Labels = labels(a, o.Kind)
	// Finished Jobs are kept for a day: long enough for the controller to read
	// the completion record, short enough not to accumulate.
	j.Spec = batchv1.JobSpec{BackoffLimit: ptr(int32(0)), ActiveDeadlineSeconds: ptr(deadline), TTLSecondsAfterFinished: ptr(int32(86400)),
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels(a, o.Kind), Annotations: map[string]string{"wordpress.bartl.sh/operation": o.ID}},
			Spec: r.pod(a, o.Kind)}}
	_ = controllerutil.SetControllerReference(a, j, r.Scheme)
}

// schedule submits backup requests through the same annotation an
// administrator uses. The requester may only patch the application object.
func (r *Reconciler) schedule(ctx context.Context, a *api.WordPressApplication) error {
	c := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: appName + "-backup", Namespace: a.Namespace}}
	if a.Spec.Backup == nil || a.Spec.Backup.Schedule == "" {
		return r.deleteOwned(ctx, a, c)
	}
	return r.owned(ctx, a, c, func() error {
		p := corev1.PodSpec{ServiceAccountName: requesterAccount, RestartPolicy: corev1.RestartPolicyNever,
			SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: ptr(true), RunAsUser: ptr(int64(1000)), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
			Containers: []corev1.Container{{Name: "request", Image: r.Image, Command: []string{"/usr/local/bin/controller", "--request-backup"},
				Env:             []corev1.EnvVar{{Name: "POD_NAMESPACE", Value: a.Namespace}},
				SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr(false), ReadOnlyRootFilesystem: ptr(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}}}}
		c.Spec = batchv1.CronJobSpec{Schedule: a.Spec.Backup.Schedule, ConcurrencyPolicy: batchv1.ForbidConcurrent,
			StartingDeadlineSeconds: ptr(int64(300)), SuccessfulJobsHistoryLimit: ptr(int32(1)), FailedJobsHistoryLimit: ptr(int32(2)),
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{BackoffLimit: ptr(int32(0)), ActiveDeadlineSeconds: ptr(int64(300)), Template: corev1.PodTemplateSpec{Spec: p}}}}
		if a.Spec.Backup.TimeZone != "" {
			c.Spec.TimeZone = ptr(a.Spec.Backup.TimeZone)
		}
		return nil
	})
}
