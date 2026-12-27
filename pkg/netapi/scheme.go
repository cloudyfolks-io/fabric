package netapi

import (
	"errors"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	gatewayv1 "github.com/cloudyfolks-io/fabric/pkg/apis/gateway/v1"
)

// NewScheme returns every type the controllers of the public API read or write.
func NewScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	err := errors.Join(
		clientgoscheme.AddToScheme(scheme),
		fabricv1.AddToScheme(scheme),
		netv1.AddToScheme(scheme),
		gatewayv1.AddToScheme(scheme),
		gwv1.Install(scheme),
		nadv1.AddToScheme(scheme),
	)
	return scheme, err
}
