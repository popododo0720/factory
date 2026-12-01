package compute

import (
	corev1 "k8s.io/api/core/v1"

	"github.com/popododo0720/factory/internal/domain"
)

// Why a kept run is gone, as the reason of its pod_stopped record.
const (
	GonePod   = "pod_gone"   // no pod, or one that is being deleted
	ExitedPod = "pod_exited" // its pod's container ended: phase Succeeded or Failed
)

// judge is the whole reconcile rule, pure. keep is the live runs, the ones
// minted in this pass included; pods and secrets are one complete listing
// each of the objects labelled ManagedBy.
//
//	delPods, delSecrets  every listed object whose name is not Name of a kept
//	                     run, unless it is already being deleted
//	gone                 every kept run with no usable pod: GonePod (no pod,
//	                     or one being deleted) or ExitedPod (phase Succeeded
//	                     or Failed)
//
// A pod in a phase this code does not know is usable: not known is not gone.
// A kept run whose secret is missing but whose pod is usable is left alone:
// the kubelet has read the token already, or the pod fails to start and the
// loop's deadline ends the run.
func judge(keep map[domain.PodRunID]domain.AgentID, pods []corev1.Pod, secrets []corev1.Secret) (delPods, delSecrets []string, gone map[domain.PodRunID]string) {
	kept := make(map[string]bool, len(keep))
	for run := range keep {
		kept[Name(run)] = true
	}
	podOf := make(map[string]*corev1.Pod, len(pods))
	for i := range pods {
		p := &pods[i]
		podOf[p.Name] = p
		if !kept[p.Name] && p.DeletionTimestamp == nil {
			delPods = append(delPods, p.Name)
		}
	}
	for i := range secrets {
		s := &secrets[i]
		if !kept[s.Name] && s.DeletionTimestamp == nil {
			delSecrets = append(delSecrets, s.Name)
		}
	}
	gone = map[domain.PodRunID]string{}
	for run := range keep {
		p := podOf[Name(run)]
		switch {
		case p == nil || p.DeletionTimestamp != nil:
			gone[run] = GonePod
		case p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed:
			gone[run] = ExitedPod
		}
	}
	return delPods, delSecrets, gone
}
