package network

import (
	"context"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/onsi/ginkgo/v2"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

// The install of this suite keeps the record lock on.
var _ = framework.Describe("[group:network] access", func() {
	f := framework.NewDefaultFramework("network-access")

	var admin, tenant client.Client
	var namespaceName string

	accessClient := func(user string) client.Client {
		ginkgo.GinkgoHelper()
		config, err := k8sframework.LoadConfig()
		framework.ExpectNoError(err)
		config = rest.CopyConfig(config)
		if user != "" {
			config.Impersonate = rest.ImpersonationConfig{UserName: user}
		}
		scheme, err := netapi.NewScheme()
		framework.ExpectNoError(err)
		c, err := client.New(config, client.Options{Scheme: scheme})
		framework.ExpectNoError(err)
		return c
	}

	// A policy refuses also a user that RBAC lets write.
	accessRefused := func(err error) {
		ginkgo.GinkgoHelper()
		framework.ExpectTrue(err != nil && strings.Contains(err.Error(), "ValidatingAdmissionPolicy"), "a policy should refuse, got %v", err)
	}

	ginkgo.BeforeEach(func(ctx context.Context) {
		namespaceName = f.Namespace.Name
		user := "access-tenant-" + namespaceName
		admin = accessClient("")
		tenant = accessClient(user)

		subjects := []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: user}}
		framework.ExpectNoError(admin.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespaceName, Name: "network-edit"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "fabric-network-edit"},
			Subjects:   subjects,
		}))

		// Rights on the records, so that the policy is what refuses the tenant.
		role := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: user},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{fabricv1.SchemeGroupVersion.Group},
				Resources: []string{"vpcs"},
				Verbs:     []string{"create"},
			}},
		}
		binding := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: user},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: user},
			Subjects:   subjects,
		}
		for _, obj := range []client.Object{role, binding} {
			framework.ExpectNoError(admin.Create(ctx, obj))
			ginkgo.DeferCleanup(func(ctx context.Context) {
				framework.ExpectNoError(client.IgnoreNotFound(admin.Delete(ctx, obj)))
			})
		}
	})

	ginkgo.It("keeps a tenant away from records, admin kinds and the record name", func(ctx context.Context) {
		network := &netv1.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespaceName, Name: "mine"},
			Spec:       netv1.NetworkSpec{CIDRs: []string{"10.213.0.0/16"}},
		}
		ginkgo.By("Creating a Network as the tenant")
		framework.WaitUntil(time.Second, time.Minute, func(context.Context) (bool, error) {
			err := tenant.Create(ctx, network.DeepCopy(), client.DryRunAll)
			return err == nil, ignoreForbidden(err)
		}, "the role of the tenant does not count")

		ginkgo.By("Writing a record")
		accessRefused(tenant.Create(ctx, &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "access-" + namespaceName}}, client.DryRunAll))

		ginkgo.By("Writing an admin kind")
		err := tenant.Create(ctx, &netv1.ProviderNetwork{
			ObjectMeta: metav1.ObjectMeta{Name: "access"},
			Spec:       netv1.ProviderNetworkSpec{DefaultInterface: "eth0"},
		}, client.DryRunAll)
		framework.ExpectTrue(k8serrors.IsForbidden(err), "got %v", err)

		ginkgo.By("Setting the record name")
		adopting := network.DeepCopy()
		adopting.Annotations = map[string]string{netv1.AnnotationRecordName: "ovn-cluster"}
		accessRefused(tenant.Create(ctx, adopting, client.DryRunAll))
		framework.ExpectNoError(tenant.Create(ctx, network))
		changed := network.DeepCopy()
		changed.Annotations = map[string]string{netv1.AnnotationRecordName: "ovn-cluster"}
		accessRefused(tenant.Patch(ctx, changed, client.MergeFrom(network), client.DryRunAll))
	})

	ginkgo.It("refuses an ElasticIP over the object count quota", func(ctx context.Context) {
		name := corev1.ResourceName("count/elasticips." + netv1.GroupVersion.Group)
		quota := &corev1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespaceName, Name: "addresses"},
			Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{name: resource.MustParse("1")}},
		}
		framework.ExpectNoError(admin.Create(ctx, quota))
		framework.WaitUntil(time.Second, time.Minute, func(ctx context.Context) (bool, error) {
			err := admin.Get(ctx, client.ObjectKeyFromObject(quota), quota)
			_, counted := quota.Status.Used[name]
			return counted, err
		}, "the quota is not counted")

		address := func(objectName string) *netv1.ElasticIP {
			return &netv1.ElasticIP{ObjectMeta: metav1.ObjectMeta{Namespace: namespaceName, Name: objectName}}
		}
		framework.ExpectNoError(tenant.Create(ctx, address("first")))
		err := tenant.Create(ctx, address("second"))
		framework.ExpectTrue(k8serrors.IsForbidden(err) && strings.Contains(err.Error(), "exceeded quota"), "got %v", err)
		framework.ExpectNoError(tenant.Delete(ctx, address("first")))
	})
})

func ignoreForbidden(err error) error {
	if k8serrors.IsForbidden(err) {
		return nil
	}
	return err
}
