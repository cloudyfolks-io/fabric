package framework

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/kubernetes/test/e2e/framework"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

// NewNetClient returns a client of the public network API and of the core kinds.
func NewNetClient() client.Client {
	ginkgo.GinkgoHelper()

	config, err := framework.LoadConfig()
	ExpectNoError(err)
	// Custom resources have no protobuf.
	config.ContentType, config.AcceptContentTypes = "", ""
	scheme := runtime.NewScheme()
	ExpectNoError(clientgoscheme.AddToScheme(scheme))
	ExpectNoError(netv1.AddToScheme(scheme))
	c, err := client.New(config, client.Options{Scheme: scheme})
	ExpectNoError(err)
	return c
}

const exitCodeLabel = "exit code "

// ReportExitCode makes a shell command print its exit code and succeed, so that a failure
// of the command differs from a failure to run it, for example in a pod that is gone.
func ReportExitCode(command string) string {
	return command + `; printf '\n` + exitCodeLabel + `%d\n' $?`
}

// CheckExitCode expects that the output of such a command ends with one of the codes.
func CheckExitCode(out string, codes ...int) error {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for _, code := range codes {
		if lines[len(lines)-1] == exitCodeLabel+strconv.Itoa(code) {
			return nil
		}
	}
	return fmt.Errorf("want exit code %v, got output %q", codes, out)
}

// CheckUnanswered expects that curl, run with its errors on stdout, got no answer at
// all. Either its time ran out, or nobody told the MAC of a neighbor: an isolated Subnet
// drops ARP between its ports, and the kernel gives up about when curl does. A refused
// connection has reached the host, and a source without a route proves nothing.
func CheckUnanswered(out string) error {
	const timedOut, failedToConnect = 28, 7
	if strings.Contains(out, "Host is unreachable") || strings.Contains(out, "No route to host") {
		return CheckExitCode(out, timedOut, failedToConnect)
	}
	return CheckExitCode(out, timedOut)
}

func netReady(generation int64, s netv1.Status) bool {
	ready := meta.FindStatusCondition(s.Conditions, netv1.ConditionReady)
	return ready != nil && ready.Status == "True" && ready.ObservedGeneration == generation
}

// WaitNetReady reads obj until it is Ready for its current spec. status is the Status
// inside obj, for example &subnet.Status.Status.
func WaitNetReady(c client.Client, obj client.Object, status *netv1.Status) {
	ginkgo.GinkgoHelper()

	key := client.ObjectKeyFromObject(obj)
	WaitUntil(2*time.Second, timeout, func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, key, obj); err != nil {
			return handleWaitingAPIError(err, false, "reading %T %s", obj, key)
		}
		if netReady(obj.GetGeneration(), *status) {
			return true, nil
		}
		Logf("%T %s is not ready: %+v", obj, key, status.Conditions)
		return false, nil
	}, "Ready of "+key.String())
}

// DeleteNetSync deletes obj and waits until it is gone.
func DeleteNetSync(c client.Client, obj client.Object) {
	ginkgo.GinkgoHelper()

	key := client.ObjectKeyFromObject(obj)
	ExpectNoError(client.IgnoreNotFound(c.Delete(context.Background(), obj)))
	WaitUntil(2*time.Second, timeout, func(ctx context.Context) (bool, error) {
		err := c.Get(ctx, key, obj)
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}, "deletion of "+key.String())
}
