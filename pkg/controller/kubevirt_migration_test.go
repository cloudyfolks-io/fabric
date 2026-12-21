package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kubevirtv1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const (
	migrationUID  = types.UID("mig-uid-1")
	migrationLsp  = "vm1.default"
	migrationSrc  = "node-src"
	migrationDest = "node-dst"
)

func migrationPod(name, app, node string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: metav1.NamespaceDefault,
			Labels: map[string]string{
				kubevirtv1.AppLabel:          app,
				kubevirtv1.MigrationJobLabel: string(migrationUID),
			},
		},
		Spec: corev1.PodSpec{NodeName: node},
	}
}

// schedulingMigrationController returns a controller that sees the migration
// "mig1" of the VMI "vm1" in phase Scheduling, as KubeVirt writes it: the
// migration has no Status.MigrationState yet and the VMI has no migration
// state for it yet either.
func schedulingMigrationController(t *testing.T, pods ...*corev1.Pod) *fakeController {
	t.Helper()
	return phaseMigrationController(t, kubevirtv1.MigrationScheduling, pods...)
}

// phaseMigrationController is schedulingMigrationController with the
// migration in the given phase.
func phaseMigrationController(t *testing.T, phase kubevirtv1.VirtualMachineInstanceMigrationPhase, pods ...*corev1.Pod) *fakeController {
	t.Helper()
	return migrationStateController(t, phase, nil, pods...)
}

// migrationStateController is phaseMigrationController with the given migration state on the VMI.
func migrationStateController(t *testing.T, phase kubevirtv1.VirtualMachineInstanceMigrationPhase, state *kubevirtv1.VirtualMachineInstanceMigrationState, pods ...*corev1.Pod) *fakeController {
	t.Helper()
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: pods})
	require.NoError(t, err)

	mockCtrl := gomock.NewController(t)
	mockVMIMs := kubecli.NewMockVirtualMachineInstanceMigrationInterface(mockCtrl)
	mockVMIs := kubecli.NewMockVirtualMachineInstanceInterface(mockCtrl)
	mockKubevirt := kubecli.NewMockKubevirtClient(mockCtrl)
	mockKubevirt.EXPECT().VirtualMachineInstanceMigration(metav1.NamespaceDefault).Return(mockVMIMs).AnyTimes()
	mockKubevirt.EXPECT().VirtualMachineInstance(metav1.NamespaceDefault).Return(mockVMIs).AnyTimes()
	mockVMIMs.EXPECT().Get(gomock.Any(), "mig1", gomock.Any()).Return(&kubevirtv1.VirtualMachineInstanceMigration{
		ObjectMeta: metav1.ObjectMeta{Name: "mig1", Namespace: metav1.NamespaceDefault, UID: migrationUID},
		Spec:       kubevirtv1.VirtualMachineInstanceMigrationSpec{VMIName: "vm1"},
		Status:     kubevirtv1.VirtualMachineInstanceMigrationStatus{Phase: phase},
	}, nil).AnyTimes()
	mockVMIs.EXPECT().Get(gomock.Any(), "vm1", gomock.Any()).Return(&kubevirtv1.VirtualMachineInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "vm1", Namespace: metav1.NamespaceDefault},
		Status:     kubevirtv1.VirtualMachineInstanceStatus{NodeName: migrationSrc, MigrationState: state},
	}, nil).AnyTimes()
	fc.fakeController.config.KubevirtClient = mockKubevirt

	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(false, map[string]string{"pod": "default/vm1"}).
		Return([]ovnnb.LogicalSwitchPort{{Name: migrationLsp}}, nil).AnyTimes()
	return fc
}

// TestMigrationSchedulingAddsTheTargetChassis is the regression test of the
// live migration whose target pod waited 30 s for its port and then hung
// until KubeVirt's 15 min pending timeout: the handler skipped every
// migration without Status.MigrationState, which KubeVirt leaves nil in
// Scheduling, so requested-chassis never named the target node.
func TestMigrationSchedulingAddsTheTargetChassis(t *testing.T) {
	fc := schedulingMigrationController(t,
		// The hotplug attachment pod carries the same migration label and is
		// not scheduled yet; the handler must take the virt-launcher pod.
		migrationPod("hp-volume-abc", "hotplug-disk", ""),
		migrationPod("virt-launcher-vm1-xyz", "virt-launcher", migrationDest),
	)
	fc.mockOvnClient.EXPECT().SetLogicalSwitchPortMigrateOptions(migrationLsp, migrationSrc, migrationDest).Return(nil).Times(1)

	require.NoError(t, fc.fakeController.handleAddOrUpdateVMIMigration("default/mig1"))
}

// TestMigrationPendingAddsTheTargetChassis is the regression test of the
// port that flapped between the source and the target chassis for 5 to 7 s
// before a live migration of a VM with a hotplugged volume (S1-25): KubeVirt
// runs the target pod while the migration is still Pending, and the handler
// set requested-chassis only from Scheduling on.
func TestMigrationPendingAddsTheTargetChassis(t *testing.T) {
	fc := phaseMigrationController(t, kubevirtv1.MigrationPending,
		migrationPod("hp-volume-abc", "hotplug-disk", ""),
		migrationPod("virt-launcher-vm1-xyz", "virt-launcher", migrationDest),
	)
	fc.mockOvnClient.EXPECT().SetLogicalSwitchPortMigrateOptions(migrationLsp, migrationSrc, migrationDest).Return(nil).Times(1)

	require.NoError(t, fc.fakeController.handleAddOrUpdateVMIMigration("default/mig1"))
}

func TestMigrationSchedulingRequeuesUntilTheTargetPodIsCached(t *testing.T) {
	fc := schedulingMigrationController(t)
	fc.mockOvnClient.EXPECT().SetLogicalSwitchPortMigrateOptions(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	err := fc.fakeController.handleAddOrUpdateVMIMigration("default/mig1")
	require.Error(t, err, "a migration in Scheduling without its target pod in the cache must be requeued")
}

func TestMigrationTargetPod(t *testing.T) {
	require.Nil(t, migrationTargetPod(nil))

	launcher := migrationPod("virt-launcher-vm1", "virt-launcher", migrationDest)
	hotplug := migrationPod("hp-volume-vm1", "hotplug-disk", migrationDest)
	require.Same(t, launcher, migrationTargetPod([]*corev1.Pod{hotplug, launcher}))

	other := migrationPod("other", "", migrationDest)
	require.Same(t, other, migrationTargetPod([]*corev1.Pod{other}))
}

// finishedMigrationController sees the finished migration "mig1" of the VMI "vm1", which the VMI
// never recorded, next to the given other migrations.
func finishedMigrationController(t *testing.T, phase kubevirtv1.VirtualMachineInstanceMigrationPhase, state *kubevirtv1.VirtualMachineInstanceMigrationState, others []kubevirtv1.VirtualMachineInstanceMigration, pods ...*corev1.Pod) *fakeController {
	t.Helper()
	fc := migrationStateController(t, phase, state, pods...)
	mockVMIMs := fc.fakeController.config.KubevirtClient.VirtualMachineInstanceMigration(metav1.NamespaceDefault).(*kubecli.MockVirtualMachineInstanceMigrationInterface)
	mockVMIMs.EXPECT().List(gomock.Any(), gomock.Any()).Return(&kubevirtv1.VirtualMachineInstanceMigrationList{Items: others}, nil).AnyTimes()
	return fc
}

func TestMigrationFailedWithoutVMIStateReleasesTheOptions(t *testing.T) {
	fc := finishedMigrationController(t, kubevirtv1.MigrationFailed, nil, nil,
		migrationPod("virt-launcher-vm1-xyz", "virt-launcher", migrationDest))
	fc.mockOvnClient.EXPECT().ResetLogicalSwitchPortMigrateOptions(migrationLsp, migrationSrc, migrationDest, true).Return(nil).Times(1)

	require.NoError(t, fc.fakeController.handleAddOrUpdateVMIMigration("default/mig1"))
}

func TestFinishedMigrationLeavesTheOptionsOfARunningOne(t *testing.T) {
	newer := kubevirtv1.VirtualMachineInstanceMigration{
		ObjectMeta: metav1.ObjectMeta{Name: "mig2", Namespace: metav1.NamespaceDefault, UID: "mig-uid-2"},
		Spec:       kubevirtv1.VirtualMachineInstanceMigrationSpec{VMIName: "vm1"},
		Status:     kubevirtv1.VirtualMachineInstanceMigrationStatus{Phase: kubevirtv1.MigrationScheduling},
	}
	newerPod := migrationPod("virt-launcher-vm1-new", "virt-launcher", migrationDest)
	newerPod.Labels[kubevirtv1.MigrationJobLabel] = "mig-uid-2"
	fc := finishedMigrationController(t, kubevirtv1.MigrationSucceeded,
		&kubevirtv1.VirtualMachineInstanceMigrationState{MigrationUID: migrationUID, SourceNode: migrationDest, TargetNode: migrationSrc},
		[]kubevirtv1.VirtualMachineInstanceMigration{newer}, newerPod)
	fc.mockOvnClient.EXPECT().ResetLogicalSwitchPortMigrateOptions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	require.NoError(t, fc.fakeController.handleAddOrUpdateVMIMigration("default/mig1"))
}

func TestIsSettledMigrationPod(t *testing.T) {
	fc := phaseMigrationController(t, kubevirtv1.MigrationScheduling)
	launcher := func(node string) *corev1.Pod {
		pod := migrationPod("virt-launcher-vm1", "virt-launcher", node)
		pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: kubevirtv1.SchemeGroupVersion.String(), Kind: util.KindVirtualMachineInstance, Name: "vm1"}}
		pod.Annotations = map[string]string{kubevirtv1.MigrationJobNameAnnotation: "mig0"}
		return pod
	}

	require.True(t, fc.fakeController.isSettledMigrationPod(launcher(migrationSrc)), "the former target the VM runs on")
	require.False(t, fc.fakeController.isSettledMigrationPod(launcher(migrationDest)), "a target the VM has not moved to")
}
