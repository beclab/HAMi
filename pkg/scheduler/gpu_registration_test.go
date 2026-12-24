package scheduler

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	listersv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/Project-HAMi/HAMi/pkg/api/gpu/v1alpha1"
	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func TestFilterBoundGPURegistration(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	oldGPU, oldKube := client.GPUClient, client.KubeClient
	devices := device.GetDevices()
	oldNvidia := devices[nvidia.NvidiaGPUDevice]
	devices[nvidia.NvidiaGPUDevice] = nvidia.InitNvidiaDevice(nvidia.NvidiaConfig{ResourceCountName: "hami.io/gpu"})
	t.Cleanup(func() {
		client.GPUClient, client.KubeClient = oldGPU, oldKube
		devices[nvidia.NvidiaGPUDevice] = oldNvidia
	})

	for _, tc := range []struct {
		name, policy string
		count        int
	}{
		{"default", "", 1},
		{"all", nvidia.AppPodGPUConsumePolicyAll, 1},
		{"single", nvidia.AppPodGPUConsumePolicySingle, 1},
		{"split", nvidia.AppPodGPUConsumePolicySplit, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := appPod("server")
			p.Name, p.UID = "model", "uid-1"
			p.Labels[nvidia.AppPodGPUConsumePolicyKey] = tc.policy
			p.Spec.Containers = []corev1.Container{{
				Name: "model",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					"hami.io/gpu": *resource.NewQuantity(int64(tc.count), resource.DecimalSI),
				}},
			}}
			builder := ctrlfake.NewClientBuilder().WithScheme(scheme)
			var cards []*util.DeviceInfo
			for i := 0; i < tc.count; i++ {
				b := appBinding("server")
				b.Name = fmt.Sprintf("binding-%d", i)
				b.Spec.UUID = fmt.Sprintf("GPU-%d", i)
				b.Spec.PodSelector = &metav1.LabelSelector{}
				builder.WithObjects(b)
				cards = append(cards, &util.DeviceInfo{
					ID: b.Spec.UUID, Index: uint(i), Type: nvidia.NvidiaGPUDevice,
					Count: 10, Devmem: 24576, Devcore: 100, Health: true,
				})
			}
			client.GPUClient = builder.Build()
			client.KubeClient = fake.NewSimpleClientset(p)
			s := NewScheduler()
			index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			s.nodeLister = listersv1.NewNodeLister(index)
			events := record.NewFakeRecorder(4)
			s.eventRecorder = events

			update := func(name, handshake string, gpus ...*util.DeviceInfo) *corev1.Node {
				t.Helper()
				node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
					Name: name,
					Annotations: map[string]string{
						nvidia.RegisterAnnos:  util.EncodeNodeDevices(gpus),
						nvidia.HandshakeAnnos: handshake,
					},
				}}
				require.NoError(t, index.Update(node))
				return node
			}
			register := func(node *corev1.Node) {
				t.Helper()
				gpus, err := devices[nvidia.NvidiaGPUDevice].GetNodeDevices(*node)
				require.NoError(t, err)
				info := &util.NodeInfo{ID: node.Name, Node: node}
				for _, gpu := range gpus {
					info.Devices = append(info.Devices, *gpu)
				}
				s.addNode(node.Name, info)
			}
			filter := func(pod *corev1.Pod, reason string, wantNodes ...string) {
				t.Helper()
				names := []string{"master", "worker"}
				res, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod.DeepCopy(), NodeNames: &names})
				require.NoError(t, err)
				require.Empty(t, res.Error)
				var got []string
				if res.NodeNames != nil {
					got = *res.NodeNames
				}
				require.Equal(t, wantNodes, got)
				require.Len(t, events.Events, 1)
				event := <-events.Events
				require.Equal(t, reason, strings.Fields(event)[1], event)
			}

			const deleted = "Deleted_2026-01-01 00:00:00"
			filter(p, EventReasonInsufficientGPU)
			update("worker", deleted, &util.DeviceInfo{ID: "GPU-99"})
			filter(p, EventReasonInsufficientGPU)
			update("worker", "", cards...)
			filter(p, EventReasonInsufficientGPU)
			if tc.count == 2 {
				// Two single-card nodes cannot satisfy a two-card split pod.
				update("master", deleted, cards[0])
				update("worker", deleted, cards[1])
				filter(p, EventReasonInsufficientGPU)
			}

			// A different, registered GPU cannot satisfy these bindings.
			register(update("master", "Reported", &util.DeviceInfo{
				ID: "GPU-99", Type: nvidia.NvidiaGPUDevice, Count: 10, Devmem: 24576, Devcore: 100, Health: true,
			}))
			update("worker", "Requesting_2020-01-01 00:00:00", cards...)
			filter(p, EventReasonGPURegistrationPending)
			update("worker", deleted, cards...)
			filter(p, EventReasonGPURegistrationPending)

			// The informer may show either side of the handshake before addNode
			// publishes the plugin's new inventory. Neither permits placement.
			update("worker", "Reported "+time.Now().String(), cards...)
			filter(p, EventReasonGPURegistrationPending)
			update("worker", "Requesting_"+time.Now().UTC().Format(time.DateTime), cards...)
			filter(p, EventReasonGPURegistrationPending)
			snapshot := s.snapshotNodeUsage(p)
			register(update("worker", "Reported", cards...))
			// A registration during Filter belongs to the next scheduling attempt.
			names := []string{"worker"}
			usage, failed, err := s.getNodesUsageFromSnapshot(&names, snapshot)
			require.NoError(t, err)
			require.Empty(t, *usage)
			require.Equal(t, "node unregistered", failed["worker"])
			require.Empty(t, buildGPUUUIDToNodeMap(snapshot)["GPU-0"])
			filter(p, EventReasonFilteringSucceed, "worker")

			replica := p.DeepCopy()
			replica.Name, replica.UID = "replica", "uid-2"
			filter(replica, EventReasonInsufficientGPU)
		})
	}
}
