package scheduler

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/api/gpu/v1alpha1"
	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// pendingGPUNode looks for a node that could satisfy the binding policy once
// its device plugin reports again. A missing UUID alone is not evidence of a
// missed heartbeat: the GPU may have been removed permanently.
func (s *Scheduler) pendingGPUNode(
	requests util.PodDeviceRequests, bindings []*v1alpha1.GPUBinding,
	consumed map[string]struct{}, registered map[string]string, all bool,
) string {
	if s.nodeLister == nil || len(bindings) == 0 {
		return ""
	}
	bound := make(map[string]struct{}, len(bindings))
	missing := false
	for _, b := range bindings {
		id := normalizeGPUUUID(b.Spec.UUID)
		bound[id] = struct{}{}
		if _, busy := consumed[id]; !busy && registered[id] == "" {
			missing = true
		}
	}
	if !missing {
		return ""
	}

	nodes, err := s.nodeLister.List(labels.Set(config.NodeLabelSelector).AsSelector())
	if err != nil {
		klog.ErrorS(err, "Failed to list nodes for GPU registration check")
		return ""
	}
	for _, vendor := range boundDeviceTypes {
		required := 0
		for _, ctr := range requests {
			required += int(ctr[vendor].Nums)
		}
		if required == 0 {
			continue
		}
		if all {
			// The all policy adapts the request to the chosen node's bindings.
			required = 1
		}
		for _, node := range nodes {
			cards := reportedGPUDevices(node, vendor)
			if len(cards) < required {
				continue
			}
			free := make(map[string]struct{})
			pending := false
			for _, card := range cards {
				id := normalizeGPUUUID(card.ID)
				if _, ok := bound[id]; !ok {
					continue
				}
				if current := registered[id]; current != "" && current != node.Name {
					continue
				}
				if _, busy := consumed[id]; busy {
					if all {
						pending = false
						break
					}
					continue
				}
				if registered[id] == "" {
					pending = true
				}
				free[id] = struct{}{}
			}
			if pending && len(free) >= required {
				return node.Name
			}
		}
	}
	return ""
}

// reportedGPUDevices reads the last known inventory only as evidence for
// waiting. Reported and fresh Requesting can both precede addNode: the plugin
// updates the node first, and the scheduler acknowledges it before publishing
// the devices. An expired Requesting or Deleted waits for the next report.
func reportedGPUDevices(node *corev1.Node, vendor string) []*util.DeviceInfo {
	dev := device.GetDevices()[vendor]
	if dev == nil {
		return nil
	}
	handshake := node.Annotations[util.HandshakeAnnos[vendor]]
	switch {
	case handshake == "Reported", strings.HasPrefix(handshake, "Reported "),
		strings.HasPrefix(handshake, "Requesting_"),
		handshake == "Deleted", strings.HasPrefix(handshake, "Deleted_"):
	default:
		return nil
	}

	cards, err := dev.GetNodeDevices(*node)
	if err != nil {
		return nil
	}
	return cards
}
