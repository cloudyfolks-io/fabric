// Package network holds the end-to-end tests of the public network API.
//
// The suite runs on one kind cluster with an IPv4 overlay. A second docker network is
// the physical network of the ProviderNetwork and the ExternalNetwork of the suite. On
// it are a container "outside", which is the world beyond the cluster, and a BGP peer.
package network

import (
	"encoding/json"
	"flag"
	"testing"

	"k8s.io/component-base/logs"
	"k8s.io/klog/v2"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/kubernetes/test/e2e/framework/config"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

func init() {
	klog.SetOutput(ginkgo.GinkgoWriter)

	config.CopyFlags(config.Flags, flag.CommandLine)
	k8sframework.RegisterCommonFlags(flag.CommandLine)
	k8sframework.RegisterClusterFlags(flag.CommandLine)
}

func TestE2E(t *testing.T) {
	k8sframework.AfterReadingAllFlags(&k8sframework.TestContext)

	logs.InitLogs()
	defer logs.FlushLogs()
	klog.EnableContextualLogging(true)

	gomega.RegisterFailHandler(k8sframework.Fail)

	suiteConfig, reporterConfig := k8sframework.CreateGinkgoConfig()
	klog.Infof("Starting e2e run %q on Ginkgo node %d", k8sframework.RunID, suiteConfig.ParallelProcess)
	ginkgo.RunSpecs(t, "fabric network e2e suite", suiteConfig, reporterConfig)
}

// env is the surroundings of the cluster, the same in every process of the suite.
var env environment

var _ = ginkgo.SynchronizedBeforeSuite(func() []byte {
	// Cleanups of a BeforeSuite run after the last process is done.
	data, err := json.Marshal(setupEnvironment())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	return data
}, func(data []byte) {
	gomega.Expect(json.Unmarshal(data, &env)).To(gomega.Succeed())
})
