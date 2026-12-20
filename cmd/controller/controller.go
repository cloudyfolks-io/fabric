package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"

	v1 "k8s.io/api/authorization/v1"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"kernel.org/pub/linux/libs/security/libcap/cap"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager/signals"

	"github.com/cloudyfolks-io/fabric/pkg/apis/fabric"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/controller"
	"github.com/cloudyfolks-io/fabric/pkg/metrics"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/versions"
)

const ovnLeaderResource = "fabric-controller"

func CmdMain() {
	defer klog.Flush()

	klog.Info(versions.String())

	currentCaps := cap.GetProc()
	klog.Infof("current capabilities: %s", currentCaps.String())

	config, err := controller.ParseFlags()
	if err != nil {
		util.LogFatalAndExit(err, "failed to parse config")
	}

	perm, err := strconv.ParseUint(config.LogPerm, 8, 32)
	if err != nil {
		util.LogFatalAndExit(err, "failed to parse log-perm")
	}
	util.InitLogFilePerm("fabric-controller", os.FileMode(perm))

	if err := checkPermission(config); err != nil {
		util.LogFatalAndExit(err, "failed to check permission")
	}
	utilruntime.Must(fabricv1.AddToScheme(scheme.Scheme))

	ctrl.SetLogger(klog.NewKlogr())
	ctx := signals.SetupSignalHandler()
	go func() {
		metricsAddrs := util.GetDefaultListenAddr()
		servePprofInMetricsServer := config.EnableMetrics && slices.Contains(metricsAddrs, "0.0.0.0")
		metrics.StartPprofServerIfNeeded(ctx, config.EnablePprof, servePprofInMetricsServer, "127.0.0.1", int(config.PprofPort))
		metrics.StartMetricsOrHealthServer(ctx, config.EnableMetrics, metricsAddrs, int(config.PprofPort), config.KubeRestConfig, config.SecureServing, servePprofInMetricsServer, config.TLSMinVersion, config.TLSMaxVersion, config.TLSCipherSuites)

		<-ctx.Done()
	}()

	recorder := record.NewBroadcaster().NewRecorder(scheme.Scheme, apiv1.EventSource{
		Component: ovnLeaderResource,
		Host:      os.Getenv(util.EnvNodeName),
	})
	identity := controller.LeaderElectionIdentity(config.PodName)
	klog.InfoS("leader election", "lease", config.PodNamespace+"/"+ovnLeaderResource, "identity", identity)
	rl, err := resourcelock.NewFromKubeconfig(resourcelock.LeasesResourceLock,
		config.PodNamespace,
		ovnLeaderResource,
		resourcelock.ResourceLockConfig{
			Identity:      identity,
			EventRecorder: recorder,
		},
		config.KubeRestConfig,
		config.LeaderElection.RenewDeadline)
	if err != nil {
		klog.Fatalf("error creating lock: %v", err)
	}

	elector, err := controller.NewLeaderElector(rl, config.LeaderElection, ovnLeaderResource, leaderelection.LeaderCallbacks{
		OnStartedLeading: func(ctx context.Context) {
			controller.Run(ctx, config)
		},
		OnStoppedLeading: func() {
			select {
			case <-ctx.Done():
				klog.InfoS("Requested to terminate, exiting")
				releaseCtx, cancel := context.WithTimeout(context.Background(), config.LeaderElection.RenewDeadline)
				defer cancel()
				if released, err := controller.ReleaseLease(releaseCtx, rl); err != nil {
					klog.ErrorS(err, "failed to release the lease")
				} else if released {
					klog.InfoS("released the lease", "identity", identity)
				}
				klog.FlushAndExit(klog.ExitFlushTimeout, 0)
			default:
				klog.ErrorS(nil, "leaderelection lost")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}
		},
	})
	if err != nil {
		klog.Fatalf("error creating leader elector: %v", err)
	}
	elector.Run(ctx)
}

func checkPermission(config *controller.Configuration) error {
	resources := []string{"vpcs", "subnets", "ips", "vlans"}
	for _, res := range resources {
		req := &v1.SelfSubjectAccessReview{
			Spec: v1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &v1.ResourceAttributes{
					Verb:     "watch",
					Group:    fabric.GroupName,
					Resource: res,
				},
			},
		}
		resp, err := config.KubeClient.AuthorizationV1().SelfSubjectAccessReviews().Create(context.Background(), req, metav1.CreateOptions{})
		if err != nil {
			klog.Errorf("failed to get permission for resource %s, %v", res, err)
			return err
		}
		if !resp.Status.Allowed {
			return fmt.Errorf("no permission to watch resource %s, %s", res, resp.Status.Reason)
		}
	}
	return nil
}
