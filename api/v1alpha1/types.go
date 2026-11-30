// SPDX-License-Identifier: Apache-2.0

// Package v1alpha1 declares the WordPressApplication intent and its observed status.
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupVersion identifies the package API.
var GroupVersion = schema.GroupVersion{Group: "wordpress.bartl.sh", Version: "v1alpha1"}

// SchemeBuilder registers the package types.
var SchemeBuilder = runtime.NewSchemeBuilder(func(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &WordPressApplication{}, &WordPressApplicationList{})
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
})

// AddToScheme adds the package types to a scheme.
var AddToScheme = SchemeBuilder.AddToScheme

// Operation kinds and phases. Kinds name the finite native work a Job performs.
const (
	KindPrepare = "prepare"
	KindCapture = "capture"
	KindPublish = "publish"

	PhaseDraining   = "Draining"
	PhaseRunning    = "Running"
	PhaseSucceeded  = "Succeeded"
	PhaseFailed     = "Failed"
	PhasePublishing = "Publishing"
)

// Identity is the stable installation and application identity. It survives
// recovery and is independent of placement or package version.
type Identity struct {
	Installation string `json:"installation"`
	Instance     string `json:"instance"`
}

// BackupSpec references the Restic repository and its scoped credentials.
type BackupSpec struct {
	Repository   string `json:"repository"`
	ReaderSecret string `json:"readerSecret"`
	WriterSecret string `json:"writerSecret"`
	Schedule     string `json:"schedule,omitempty"`
	TimeZone     string `json:"timeZone,omitempty"`
}

// IngressSpec optionally publishes the serving Service.
type IngressSpec struct {
	Enabled   bool   `json:"enabled"`
	Host      string `json:"host,omitempty"`
	ClassName string `json:"className,omitempty"`
	TLSSecret string `json:"tlsSecret,omitempty"`
	// SourceNamespaces may reach the serving Pod; default kube-system.
	SourceNamespaces []string `json:"sourceNamespaces,omitempty"`
}

// WordPressApplicationSpec is the administrator's intent.
type WordPressApplicationSpec struct {
	Identity            Identity    `json:"identity"`
	Version             string      `json:"version"`
	Replicas            int32       `json:"replicas"`
	Claim               string      `json:"claim"`
	StagingClaim        string      `json:"stagingClaim"`
	ConfigurationSecret string      `json:"configurationSecret"`
	BootstrapSecret     string      `json:"bootstrapSecret,omitempty"`
	Backup              *BackupSpec `json:"backup,omitempty"`
	Ingress             IngressSpec `json:"ingress"`
	// JobDeadlineSeconds bounds every finite Job so a hung native or Restic
	// call cannot keep the application stopped indefinitely.
	JobDeadlineSeconds int64 `json:"jobDeadlineSeconds,omitempty"`
}

// Operation is the one finite lifecycle step currently owned by the controller.
type Operation struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	Phase        string `json:"phase"`
	Version      string `json:"version"`
	Claim        string `json:"claim"`
	StagingClaim string `json:"stagingClaim"`
	Request      string `json:"request,omitempty"`
	Generation   int64  `json:"generation"`
	Message      string `json:"message,omitempty"`
	JobCreated   bool   `json:"jobCreated,omitempty"`
	JobUID       string `json:"jobUID,omitempty"`
	// Mutated records whether a failed prepare may have changed owned state.
	// Only such failures are sticky; the durable marker on the claim enforces it.
	Mutated bool `json:"mutated,omitempty"`
}

// BackupResult reports the outcome of the most recent backup request.
type BackupResult struct {
	Request     string      `json:"request,omitempty"`
	Operation   string      `json:"operation,omitempty"`
	Snapshot    string      `json:"snapshot,omitempty"`
	Message     string      `json:"message,omitempty"`
	Success     bool        `json:"success"`
	CompletedAt metav1.Time `json:"completedAt"`
}

// WordPressApplicationStatus is the controller's observation.
type WordPressApplicationStatus struct {
	ObservedGeneration       int64              `json:"observedGeneration,omitempty"`
	Conditions               []metav1.Condition `json:"conditions,omitempty"`
	PreparedVersion          string             `json:"preparedVersion,omitempty"`
	PreparedClaim            string             `json:"preparedClaim,omitempty"`
	Operation                *Operation         `json:"operation,omitempty"`
	Backup                   *BackupResult      `json:"backup,omitempty"`
	LastHandledBackupRequest string             `json:"lastHandledBackupRequest,omitempty"`
}

// WordPressApplication is one logical WordPress instance in its namespace.
type WordPressApplication struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              WordPressApplicationSpec   `json:"spec,omitempty"`
	Status            WordPressApplicationStatus `json:"status,omitempty"`
}

// WordPressApplicationList lists applications.
type WordPressApplicationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []WordPressApplication `json:"items"`
}

// DeepCopy returns an independent copy.
func (a *WordPressApplication) DeepCopy() *WordPressApplication {
	if a == nil {
		return nil
	}
	b := *a
	b.ObjectMeta = *a.ObjectMeta.DeepCopy()
	b.Spec.Ingress.SourceNamespaces = append([]string(nil), a.Spec.Ingress.SourceNamespaces...)
	if a.Spec.Backup != nil {
		x := *a.Spec.Backup
		b.Spec.Backup = &x
	}
	b.Status.Conditions = append([]metav1.Condition(nil), a.Status.Conditions...)
	if a.Status.Operation != nil {
		x := *a.Status.Operation
		b.Status.Operation = &x
	}
	if a.Status.Backup != nil {
		x := *a.Status.Backup
		b.Status.Backup = &x
	}
	return &b
}

// DeepCopyObject implements runtime.Object.
func (a *WordPressApplication) DeepCopyObject() runtime.Object { return a.DeepCopy() }

// DeepCopyObject implements runtime.Object.
func (a *WordPressApplicationList) DeepCopyObject() runtime.Object {
	if a == nil {
		return (*WordPressApplicationList)(nil)
	}
	b := *a
	b.ListMeta = *a.ListMeta.DeepCopy()
	b.Items = make([]WordPressApplication, len(a.Items))
	for i := range a.Items {
		b.Items[i] = *a.Items[i].DeepCopy()
	}
	return &b
}
