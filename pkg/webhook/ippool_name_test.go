package webhook

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	ovnv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

type objectCache struct {
	cache.Cache
	objects client.Client
}

func (c objectCache) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.objects.Get(ctx, key, obj, opts...)
}

// A pod names a public IPPool of its namespace, and IPAM takes the record of that pool.
func TestIPPoolAnnotationNamesAPublicPool(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := ovnv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	record := &ovnv1.IPPool{}
	record.Name = netv1.RecordName("tenant", "web")
	v := &ValidatingHook{cache: objectCache{objects: fake.NewClientBuilder().WithScheme(scheme).WithObjects(record).Build()}}

	for name, found := range map[string]bool{"web": true, record.Name: true, "other": false} {
		err := v.validateIPConflict(context.Background(), map[string]string{util.IPPoolAnnotation: name}, "tenant", "pod", nil)
		if (err == nil) != found {
			t.Errorf("pool %s: found %v, got %v", name, found, err)
		}
	}
}
