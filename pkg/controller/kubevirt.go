package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	kubevirtv1 "kubevirt.io/api/core/v1"

	"github.com/cloudyfolks-io/fabric/pkg/informer"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func (c *Controller) enqueueAddVMIMigration(obj any) {
	key := cache.MetaObjectToName(obj.(*kubevirtv1.VirtualMachineInstanceMigration)).String()
	klog.Infof("enqueue add VMI migration %s", key)
	c.addOrUpdateVMIMigrationQueue.Add(key)
}

func (c *Controller) enqueueUpdateVMIMigration(oldObj, newObj any) {
	oldVmi := oldObj.(*kubevirtv1.VirtualMachineInstanceMigration)
	newVmi := newObj.(*kubevirtv1.VirtualMachineInstanceMigration)

	if !newVmi.DeletionTimestamp.IsZero() ||
		oldVmi.Status.Phase != newVmi.Status.Phase {
		key := cache.MetaObjectToName(newVmi).String()
		klog.Infof("enqueue update VMI migration %s", key)
		c.addOrUpdateVMIMigrationQueue.Add(key)
	}
}

func (c *Controller) enqueueDeleteVM(obj any) {
	var vm *kubevirtv1.VirtualMachine
	switch t := obj.(type) {
	case *kubevirtv1.VirtualMachine:
		vm = t
	case cache.DeletedFinalStateUnknown:
		v, ok := t.Obj.(*kubevirtv1.VirtualMachine)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		vm = v
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	key := cache.MetaObjectToName(vm).String()
	klog.Infof("enqueue add VM %s", key)
	c.deleteVMQueue.Add(key)
}

func (c *Controller) handleDeleteVM(key string) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("invalid vm key: %s", key))
		return nil
	}
	vmKey := fmt.Sprintf("%s/%s", namespace, name)

	ports, err := c.OVNNbClient.ListNormalLogicalSwitchPorts(true, map[string]string{"pod": vmKey})
	if err != nil {
		klog.Errorf("failed to list lsps of vm %s: %v", vmKey, err)
		return err
	}

	for _, port := range ports {
		if err := c.config.FabricClient.FabricV1().IPs().Delete(context.Background(), port.Name, metav1.DeleteOptions{}); err != nil {
			if !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to delete ip %s, %v", port.Name, err)
				return err
			}
		}

		subnetName := port.ExternalIDs["ls"]
		if subnetName != "" {
			c.ipam.ReleaseAddressByNic(vmKey, port.Name, subnetName)
		}

		if err := c.OVNNbClient.DeleteLogicalSwitchPort(port.Name); err != nil {
			klog.Errorf("failed to delete lsp %s, %v", port.Name, err)
			return err
		}
	}

	return nil
}

func (c *Controller) handleAddOrUpdateVMIMigration(key string) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("invalid resource key: %s", key))
		return nil
	}

	vmiMigration, err := c.config.KubevirtClient.VirtualMachineInstanceMigration(namespace).Get(context.TODO(), name, metav1.GetOptions{})
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("failed to get VMI migration by key %s: %w", key, err))
		return err
	}
	// KubeVirt leaves Status.MigrationState of the migration nil until the
	// migration is final, Scheduling included, and nothing below reads it:
	// the source and target nodes come from the VMI and the target pod. Do
	// not skip on it, or the target chassis never joins requested-chassis.

	vmi, err := c.config.KubevirtClient.VirtualMachineInstance(namespace).Get(context.TODO(), vmiMigration.Spec.VMIName, metav1.GetOptions{})
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("failed to get VMI by name %s: %w", vmiMigration.Spec.VMIName, err))
		return err
	}

	var srcNodeName, targetNodeName string
	if vmi.Status.MigrationState != nil && vmi.Status.MigrationState.MigrationUID == vmiMigration.UID {
		klog.Infof("current vmiMigration %s status %s, target Node %s, source Node %s, target Pod %s, source Pod %s", key,
			vmiMigration.Status.Phase,
			vmi.Status.MigrationState.TargetNode,
			vmi.Status.MigrationState.SourceNode,
			vmi.Status.MigrationState.TargetPod,
			vmi.Status.MigrationState.SourcePod)
		srcNodeName = vmi.Status.MigrationState.SourceNode
		targetNodeName = vmi.Status.MigrationState.TargetNode
	} else {
		if vmi.Status.MigrationState != nil {
			klog.Infof("current vmiMigration %s status %s, vmi MigrationState is stale", key, vmiMigration.Status.Phase)
		} else {
			klog.Infof("current vmiMigration %s status %s, vmi MigrationState is nil", key, vmiMigration.Status.Phase)
		}

		if vmiMigration.Status.Phase == kubevirtv1.MigrationSucceeded {
			klog.V(3).Infof("VirtualMachineInstanceMigration %s migration state is Succeeded but VMI migration state is stale or nil, skipping", key)
			return nil
		}
		// A migration that failed before the VMI recorded it may still have set the options
		// while it was Pending or Scheduling.
		if vmiMigration.Status.Phase == kubevirtv1.MigrationFailed {
			pod, err := c.getMigrationTargetPod(vmiMigration)
			if err != nil {
				return err
			}
			if pod != nil {
				targetNodeName = pod.Spec.NodeName
			}
		}
	}
	if vmiMigration.Status.Phase == kubevirtv1.MigrationFailed && srcNodeName == "" {
		if srcNodeName = vmi.Status.NodeName; srcNodeName == "" {
			return nil
		}
	}
	if vmiMigration.Status.Phase == kubevirtv1.MigrationSucceeded || vmiMigration.Status.Phase == kubevirtv1.MigrationFailed {
		// a finished migration replayed after a restart must not reset the options of a running one
		running, err := c.hasOtherRunningMigration(vmiMigration)
		if err != nil {
			return err
		}
		if running {
			klog.Infof("skip resetting migrate options for VMI migration %s, another migration of the VMI is running", key)
			return nil
		}
	}

	lsps, err := c.OVNNbClient.ListNormalLogicalSwitchPorts(false, map[string]string{"pod": fmt.Sprintf("%s/%s", vmi.Namespace, vmi.Name)})
	if err != nil {
		klog.Errorf("failed to list logical switch ports for vmi %s/%s, %v", vmi.Namespace, vmi.Name, err)
		return err
	}

	portNames := make([]string, 0, len(lsps))
	for _, lsp := range lsps {
		portNames = append(portNames, lsp.Name)
	}

	klog.Infof("collected port names of vmi %s, port names are %v", vmi.Name, strings.Join(portNames, ", "))

	switch vmiMigration.Status.Phase {
	// KubeVirt creates the target pod while the migration is still Pending
	// (a VM with hotplugged volumes stays Pending until the attachment pod of
	// the target is ready). The CNI plugs the target pod as soon as it runs;
	// without the target in requested-chassis its chassis claims the port
	// and takes it from the source while the VM still runs there.
	case kubevirtv1.MigrationPending, kubevirtv1.MigrationScheduling:
		targetPod, err := c.getMigrationTargetPod(vmiMigration)
		if err != nil {
			return err
		}

		if targetPod != nil {
			sourceNode := srcNodeName
			if sourceNode == "" {
				sourceNode = vmi.Status.NodeName
			}

			if sourceNode == "" || targetPod.Spec.NodeName == "" || sourceNode == targetPod.Spec.NodeName {
				klog.Warningf("VM pod %s/%s migration setup skipped, source node: %s, target node: %s (migration job UID: %s)",
					targetPod.Namespace, targetPod.Name, sourceNode, targetPod.Spec.NodeName, vmiMigration.UID)
				// The source or target node may not be known yet while the migration is still
				// in the Scheduling phase; this produces no further phase-change event, so
				// return an error to requeue with rate limiting and retry once scheduling
				// completes, instead of dropping the event.
				// https://github.com/cloudyfolks-io/fabric/issues/6823
				if sourceNode == "" || targetPod.Spec.NodeName == "" {
					return fmt.Errorf("VM pod %s/%s migration setup deferred, source node %q, target node %q not ready yet (migration job UID %s)",
						targetPod.Namespace, targetPod.Name, sourceNode, targetPod.Spec.NodeName, vmiMigration.UID)
				}
				return nil
			}

			klog.Infof("VM pod %s/%s is migrating from %s to %s (migration job UID: %s)",
				targetPod.Namespace, targetPod.Name, sourceNode, targetPod.Spec.NodeName, vmiMigration.UID)

			for _, portName := range portNames {
				if err := c.OVNNbClient.SetLogicalSwitchPortMigrateOptions(portName, sourceNode, targetPod.Spec.NodeName); err != nil {
					err = fmt.Errorf("failed to set migrate options for VM pod lsp %s: %w", portName, err)
					klog.Error(err)
					return err
				}
				klog.Infof("successfully set migrate options for lsp %s from %s to %s", portName, sourceNode, targetPod.Spec.NodeName)
			}
		} else {
			// The pod informer may not have the target pod yet. A migration
			// in Scheduling produces no further phase change until its target
			// pod is ready, and the target pod never gets ready before the
			// target chassis may claim the port: requeue instead of dropping.
			return fmt.Errorf("target pod of migration %s (job UID %s) is not in the cache yet", key, vmiMigration.UID)
		}
	case kubevirtv1.MigrationSucceeded:
		for _, portName := range portNames {
			klog.Infof("migrate end reset options for lsp %s from %s to %s, migration succeeded", portName, srcNodeName, targetNodeName)
			if err := c.OVNNbClient.ResetLogicalSwitchPortMigrateOptions(portName, srcNodeName, targetNodeName, false); err != nil {
				err = fmt.Errorf("failed to clean migrate options for lsp %s, %w", portName, err)
				klog.Error(err)
				return err
			}
		}
	case kubevirtv1.MigrationFailed:
		for _, portName := range portNames {
			klog.Infof("migrate end reset options for lsp %s from %s to %s, migration failed", portName, srcNodeName, targetNodeName)
			if err := c.OVNNbClient.ResetLogicalSwitchPortMigrateOptions(portName, srcNodeName, targetNodeName, true); err != nil {
				err = fmt.Errorf("failed to clean migrate options for lsp %s, %w", portName, err)
				klog.Error(err)
				return err
			}
		}
	}
	return nil
}

func (c *Controller) getMigrationTargetPod(vmiMigration *kubevirtv1.VirtualMachineInstanceMigration) (*corev1.Pod, error) {
	selector := labels.SelectorFromSet(labels.Set{kubevirtv1.MigrationJobLabel: string(vmiMigration.UID)})
	pods, err := c.podsLister.Pods(vmiMigration.Namespace).List(selector)
	if err != nil {
		err = fmt.Errorf("failed to list pods with migration job UID %s: %w", vmiMigration.UID, err)
		klog.Error(err)
		return nil, err
	}
	return migrationTargetPod(pods), nil
}

// hasOtherRunningMigration reports whether another unfinished migration of the VMI has its target pod.
func (c *Controller) hasOtherRunningMigration(vmiMigration *kubevirtv1.VirtualMachineInstanceMigration) (bool, error) {
	migrations, err := c.config.KubevirtClient.VirtualMachineInstanceMigration(vmiMigration.Namespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		err = fmt.Errorf("failed to list VMI migrations in namespace %s: %w", vmiMigration.Namespace, err)
		klog.Error(err)
		return false, err
	}
	for _, other := range migrations.Items {
		if other.UID == vmiMigration.UID || other.Spec.VMIName != vmiMigration.Spec.VMIName || other.IsFinal() {
			continue
		}
		pod, err := c.getMigrationTargetPod(&other)
		if err != nil || pod != nil {
			return pod != nil, err
		}
	}
	return false, nil
}

// migrationTargetPod returns the virt-launcher pod among the pods that carry
// the migration job label. KubeVirt puts the same label on the hotplug
// attachment pod of a VM with hotplugged volumes; that pod has no port of the
// VM and may not be scheduled yet. Without a virt-launcher pod it returns the
// first pod, as before.
func migrationTargetPod(pods []*corev1.Pod) *corev1.Pod {
	if len(pods) == 0 {
		return nil
	}
	for _, pod := range pods {
		if pod.Labels[kubevirtv1.AppLabel] == "virt-launcher" {
			return pod
		}
	}
	return pods[0]
}

func (c *Controller) isKubevirtCRDInstalled() (bool, error) {
	return util.APIResourceExists(c.config.KubevirtClient.Discovery(),
		kubevirtv1.GroupVersion.String(),
		util.KindVirtualMachine,
		util.KindVirtualMachineInstance,
		util.KindVirtualMachineInstanceMigration,
	)
}

func (c *Controller) StartKubevirtInformerFactory(ctx context.Context, kubevirtInformerFactory informer.KubeVirtInformerFactory) {
	ticker := time.NewTicker(10 * time.Second)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ok, err := c.isKubevirtCRDInstalled()
				if err != nil {
					klog.Errorf("checking kubevirt CRD exists: %v", err)
					continue
				}
				if ok {
					klog.Info("Start kubevirt informer")
					vmiMigrationInformer := kubevirtInformerFactory.VirtualMachineInstanceMigration()
					vmInformer := kubevirtInformerFactory.VirtualMachine()

					kubevirtInformerFactory.Start(ctx.Done())
					if !cache.WaitForCacheSync(ctx.Done(), vmiMigrationInformer.HasSynced, vmInformer.HasSynced) {
						util.LogFatalAndExit(nil, "failed to wait for kubevirt caches to sync")
					}

					if c.config.EnableLiveMigrationOptimize {
						if _, err := vmiMigrationInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
							AddFunc:    c.enqueueAddVMIMigration,
							UpdateFunc: c.enqueueUpdateVMIMigration,
						}); err != nil {
							util.LogFatalAndExit(err, "failed to add VMI Migration event handler")
						}
					}

					if _, err := vmInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
						DeleteFunc: c.enqueueDeleteVM,
					}); err != nil {
						util.LogFatalAndExit(err, "failed to add vm event handler")
					}
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
}
