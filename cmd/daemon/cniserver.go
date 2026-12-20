package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubeinformers "k8s.io/client-go/informers"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager/signals"

	fabricinformer "github.com/cloudyfolks-io/fabric/pkg/client/informers/externalversions"
	"github.com/cloudyfolks-io/fabric/pkg/daemon"
	"github.com/cloudyfolks-io/fabric/pkg/fileutil"
	"github.com/cloudyfolks-io/fabric/pkg/metrics"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/versions"
)

const cniLivezDialTimeout = 2 * time.Second

func main() {
	defer klog.Flush()
	config := daemon.ParseFlags()
	klog.Info(versions.String())

	if config.InstallCNIConfig {
		if err := mvCNIConf(config.CniConfDir, config.CniConfFile, config.CniConfName); err != nil {
			util.LogFatalAndExit(err, "failed to mv cni config file")
		}
		return
	}
	perm, err := strconv.ParseUint(config.LogPerm, 8, 32)
	if err != nil {
		util.LogFatalAndExit(err, "failed to parse log-perm")
	}
	util.InitLogFilePerm("fabric-cni", os.FileMode(perm))
	printCaps()

	ovs.UpdateOVSVsctlLimiter(config.OVSVsctlConcurrency)

	nicBridgeMappings, err := daemon.InitOVSBridges()
	if err != nil {
		util.LogFatalAndExit(err, "failed to initialize OVS bridges")
	}

	if err = config.Init(nicBridgeMappings); err != nil {
		util.LogFatalAndExit(err, "failed to initialize config")
	}

	if err := Retry(util.ChassisRetryMaxTimes, util.ChassisCniDaemonRetryInterval, initChassisAnno, config); err != nil {
		util.LogFatalAndExit(err, "failed to initialize ovn chassis annotation")
	}

	if err := Retry(util.MirrorsRetryMaxTimes, util.MirrorsRetryInterval, daemon.InitMirror, config); err != nil {
		util.LogFatalAndExit(err, "failed to initialize ovs mirror")
	}

	klog.Info("init node gw")
	if err = daemon.InitNodeGateway(config); err != nil {
		util.LogFatalAndExit(err, "failed to initialize node gateway")
	}

	if err := initForOS(); err != nil {
		util.LogFatalAndExit(err, "failed to do the OS initialization")
	}

	ctrl.SetLogger(klog.NewKlogr())
	ctx := signals.SetupSignalHandler()
	stopCh := ctx.Done()
	podInformerFactory := kubeinformers.NewSharedInformerFactoryWithOptions(config.KubeClient, 0,
		kubeinformers.WithTransform(util.TrimManagedFields),
		kubeinformers.WithTweakListOptions(func(listOption *v1.ListOptions) {
			listOption.FieldSelector = "spec.nodeName=" + config.NodeName + ",spec.hostNetwork=false"
			listOption.AllowWatchBookmarks = true
		}))
	nodeInformerFactory := kubeinformers.NewSharedInformerFactoryWithOptions(config.KubeClient, 0,
		kubeinformers.WithTransform(util.TrimManagedFields),
		kubeinformers.WithTweakListOptions(func(listOption *v1.ListOptions) {
			listOption.AllowWatchBookmarks = true
		}))
	fabricInformerFactory := fabricinformer.NewSharedInformerFactoryWithOptions(config.FabricClient, 0,
		fabricinformer.WithTransform(util.TrimManagedFields),
		fabricinformer.WithTweakListOptions(func(listOption *v1.ListOptions) {
			listOption.AllowWatchBookmarks = true
		}))

	caSecretInformerFactory := kubeinformers.NewSharedInformerFactoryWithOptions(config.KubeClient, 0,
		kubeinformers.WithTransform(util.TrimManagedFields),
		kubeinformers.WithTweakListOptions(func(listOption *v1.ListOptions) {
			listOption.FieldSelector = "metadata.name=" + util.DefaultOVNIPSecCA
			listOption.AllowWatchBookmarks = true
		}),
		kubeinformers.WithNamespace(os.Getenv(util.EnvPodNamespace)),
	)

	ctl, err := daemon.NewController(config, stopCh, podInformerFactory, nodeInformerFactory, caSecretInformerFactory, fabricInformerFactory)
	if err != nil {
		util.LogFatalAndExit(err, "failed to create controller")
	}

	addrs := util.GetDefaultListenAddr()
	if config.EnableVerboseConnCheck {
		for _, addr := range addrs {
			tcpListenAddr := util.JoinHostPort(addr, config.TCPConnCheckPort)
			if err := util.TCPConnectivityListen(tcpListenAddr); err != nil {
				util.LogFatalAndExit(err, "failed to start TCP listen on addr %s", addr)
			}
			udpListenAddr := util.JoinHostPort(addr, config.UDPConnCheckPort)
			if err := util.UDPConnectivityListen(udpListenAddr); err != nil {
				util.LogFatalAndExit(err, "failed to start UDP listen on addr %s", addr)
			}
		}
	}

	cniListener, cniCleanup, err := daemon.NewCNIListener(config)
	if err != nil {
		util.LogFatalAndExit(err, "failed to listen on %s", config.BindSocket)
	}
	defer cniCleanup()
	util.RegisterLivezProbe(cniSocketProbe(config.BindSocket))

	servePprofInMetricsServer := config.EnableMetrics && slices.Contains(addrs, "0.0.0.0")
	metrics.StartPprofServerIfNeeded(ctx, config.EnablePprof, servePprofInMetricsServer, "127.0.0.1", int(config.PprofPort))
	if config.EnableMetrics {
		daemon.InitMetrics()
	}
	metrics.StartMetricsOrHealthServer(ctx, config.EnableMetrics, addrs, int(config.PprofPort), nil, config.SecureServing, servePprofInMetricsServer, config.TLSMinVersion, config.TLSMaxVersion, config.TLSCipherSuites)

	klog.Info("start daemon controller")
	go ctl.Run(stopCh)
	go daemon.RunCNIServer(config, ctl, cniListener)

	<-stopCh
}

func cniSocketProbe(socket string) func() error {
	return func() error {
		conn, err := net.DialTimeout("unix", socket, cniLivezDialTimeout)
		if err != nil {
			return fmt.Errorf("dial cni socket %q: %w", socket, err)
		}
		return conn.Close()
	}
}

func mvCNIConf(configDir, configFile, confName string) error {
	cniConfPath := filepath.Join(configDir, confName)
	if info, err := os.Stat(cniConfPath); err == nil {
		if info.Mode().Perm() == 0o600 {
			klog.Infof("CNI config file %q already exists with correct permissions, skipping.", cniConfPath)
			return nil
		}
		klog.Infof("Fixing permission of existing CNI config file %q to 600", cniConfPath)
		return os.Chmod(cniConfPath, 0o600)
	}

	data, err := os.ReadFile(configFile) // #nosec G304
	if err != nil {
		klog.Errorf("failed to read cni config file %s, %v", configFile, err)
		return err
	}

	if leftovers, _ := filepath.Glob(cniConfPath + ".tmp.*"); len(leftovers) > 0 {
		for _, f := range leftovers {
			if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
				klog.Warningf("failed to remove stale temp file %s: %v", f, err)
			}
		}
	}

	klog.Infof("Installing cni config file %q to %q", configFile, cniConfPath)
	return fileutil.AtomicWriteFile(cniConfPath, data, 0o600)
}

func Retry(attempts, sleep int, f func(configuration *daemon.Configuration) error, cfg *daemon.Configuration) (err error) {
	for i := 0; ; i++ {
		err = f(cfg)
		if err == nil {
			return nil
		}
		if i >= (attempts - 1) {
			break
		}
		time.Sleep(time.Duration(sleep) * time.Second)
	}
	return err
}

func initChassisAnno(cfg *daemon.Configuration) error {
	chassisID, err := os.ReadFile(util.ChassisLoc)
	if err != nil {
		klog.Errorf("read chassis file failed, %v", err)
		return err
	}

	chassisName := strings.TrimSpace(string(chassisID))
	if chassisName == "" {
		err = errors.New("chassis id is empty")
		klog.Error(err)
		return err
	}
	patch := daemon.NodeInitAnnotations(chassisName, cfg)
	if err = util.PatchAnnotations(cfg.KubeClient.CoreV1().Nodes(), cfg.NodeName, patch); err != nil {
		klog.Errorf("failed to patch chassis and pod MTU annotations of node %s: %v", cfg.NodeName, err)
		return err
	}

	return nil
}
