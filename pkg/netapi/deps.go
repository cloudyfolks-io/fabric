package netapi

import (
	"errors"
	"fmt"

	"k8s.io/client-go/tools/record"

	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

// Deps is what a controller gets besides its manager.
type Deps struct {
	NB           ovs.NbClient
	Program      Programmer
	Addresses    Addresses
	Router       RouterPorts
	GatewayNodes GatewayNodesFunc
	// Config is the current content of the ConfigMap kube-system/fabric-network-config.
	Config   func() Config
	Recorder record.EventRecorder
}

// ErrNotBuilt is what every part that is not built yet returns.
var ErrNotBuilt = errors.New("not built yet")

// NotBuilt names the part that is not built.
func NotBuilt(part string) error {
	return fmt.Errorf("%s: %w", part, ErrNotBuilt)
}

// Refusal is why something is not permitted. Reason is a condition reason of the API.
type Refusal struct {
	Reason  string
	Message string
}

func (r *Refusal) Error() string {
	return r.Reason + ": " + r.Message
}
