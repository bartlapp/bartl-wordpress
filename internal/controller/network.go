// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"

	api "github.com/bartlapp/bartl-wordpress/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// network applies deny-by-default policies per role. Finite Jobs accept no
// traffic. Prepare and publish need the backup repository; capture needs
// nothing beyond its Pod. Serving egress is open at the network layer and
// restricted natively by WP_HTTP_BLOCK_EXTERNAL and WP_ACCESSIBLE_HOSTS.
func (r *Reconciler) network(ctx context.Context, a *api.WordPressApplication) error {
	for _, role := range []string{"app", api.KindPrepare, api.KindCapture, api.KindPublish} {
		if err := r.policy(ctx, a, role); err != nil {
			return err
		}
	}
	s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: a.Namespace}}
	if err := r.owned(ctx, a, s, func() error {
		s.Spec.Selector = labels(a, "app")
		s.Spec.PublishNotReadyAddresses = false
		s.Spec.Ports = []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromInt32(httpPort)}}
		return nil
	}); err != nil {
		return err
	}
	return r.ingress(ctx, a)
}

func (r *Reconciler) policy(ctx context.Context, a *api.WordPressApplication, role string) error {
	p := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: appName + "-" + role, Namespace: a.Namespace}}
	return r.owned(ctx, a, p, func() error {
		p.Spec = networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: labels(a, role)},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}}
		switch role {
		case "app":
			// Only the ingress controller's namespaces may reach WordPress, so
			// access-path restrictions and forwarded headers cannot be bypassed
			// from inside the cluster.
			var from []networkingv1.NetworkPolicyPeer
			for _, ns := range sourceNamespaces(a) {
				from = append(from, networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": ns}}})
			}
			p.Spec.Ingress = []networkingv1.NetworkPolicyIngressRule{{From: from, Ports: []networkingv1.NetworkPolicyPort{{Protocol: ptr(corev1.ProtocolTCP), Port: ptr(intstr.FromInt32(httpPort))}}}}
			p.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{}}
		case api.KindPrepare, api.KindPublish:
			p.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{}}
		}
		return nil
	})
}

func sourceNamespaces(a *api.WordPressApplication) []string {
	if len(a.Spec.Ingress.SourceNamespaces) > 0 {
		return a.Spec.Ingress.SourceNamespaces
	}
	return []string{"kube-system"}
}

func (r *Reconciler) ingress(ctx context.Context, a *api.WordPressApplication) error {
	ing := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: a.Namespace}}
	if !a.Spec.Ingress.Enabled {
		return r.deleteOwned(ctx, a, ing)
	}
	return r.owned(ctx, a, ing, func() error {
		t := networkingv1.PathTypePrefix
		backend := networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: appName, Port: networkingv1.ServiceBackendPort{Name: "http"}}}
		ing.Spec = networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: a.Spec.Ingress.Host,
			IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{{Path: "/", PathType: &t, Backend: backend}}}}}}}
		if a.Spec.Ingress.ClassName != "" {
			ing.Spec.IngressClassName = ptr(a.Spec.Ingress.ClassName)
		}
		if a.Spec.Ingress.TLSSecret != "" {
			ing.Spec.TLS = []networkingv1.IngressTLS{{Hosts: []string{a.Spec.Ingress.Host}, SecretName: a.Spec.Ingress.TLSSecret}}
		}
		return nil
	})
}
