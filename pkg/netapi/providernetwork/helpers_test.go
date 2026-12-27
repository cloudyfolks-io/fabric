package providernetwork_test

import (
	"context"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
)

const (
	wait = 10 * time.Second
	tick = 50 * time.Millisecond
)

func gone(api *netapitest.API, obj client.Object) bool {
	copied := obj.DeepCopyObject().(client.Object)
	return k8serrors.IsNotFound(api.Client.Get(context.Background(), client.ObjectKeyFromObject(obj), copied))
}
