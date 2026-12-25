package subnet

import (
	"context"
	"encoding/json"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// fieldOwner is the field manager of the NetworkAttachmentDefinitions.
const fieldOwner = "fabric-netapi"

const daemonSocket = "/run/openvswitch/fabric-daemon.sock"

func providerOf(s *netv1.Subnet) string {
	return s.Name + "." + s.Namespace + "." + util.OvnProvider
}

func attachmentConfig(s *netv1.Subnet) string {
	return `{"cniVersion":"0.3.0","type":"` + util.CniTypeName + `","server_socket":"` + daemonSocket + `","provider":"` + providerOf(s) + `"}`
}

// attachment returns the NetworkAttachmentDefinition with the name of the Subnet, or nil.
func (r *reconciler) attachment(ctx context.Context, s *netv1.Subnet) (*nadv1.NetworkAttachmentDefinition, error) {
	nad := &nadv1.NetworkAttachmentDefinition{}
	if err := r.client.Get(ctx, client.ObjectKeyFromObject(s), nad); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return nad, nil
}

// foreignAttachment says whether the attachment is of somebody else. One without an owner
// is taken over when it attaches to this provider.
func foreignAttachment(nad *nadv1.NetworkAttachmentDefinition, s *netv1.Subnet) bool {
	if owner := nad.Labels[netv1.LabelOwnerKind]; owner != "" {
		return owner != kind || nad.Labels[netv1.LabelOwnerName] != s.Name
	}
	config := struct {
		Provider string `json:"provider"`
	}{}
	return json.Unmarshal([]byte(nad.Spec.Config), &config) != nil || config.Provider != providerOf(s)
}

func (r *reconciler) applyAttachment(ctx context.Context, owner netapi.Owner, s *netv1.Subnet) error {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"config": attachmentConfig(s)}}}
	u.SetGroupVersionKind(nadv1.SchemeGroupVersion.WithKind("NetworkAttachmentDefinition"))
	u.SetNamespace(s.Namespace)
	u.SetName(s.Name)
	u.SetLabels(map[string]string{
		netv1.LabelOwnerKind:      owner.Kind,
		netv1.LabelOwnerNamespace: owner.Namespace,
		netv1.LabelOwnerName:      owner.Name,
		netv1.LabelOwnerUID:       string(owner.UID),
	})
	return r.client.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(fieldOwner), client.ForceOwnership)
}

func (r *reconciler) deleteAttachment(ctx context.Context, owner netapi.Owner, s *netv1.Subnet) error {
	installed, err := r.attachmentsInstalled()
	if err != nil || !installed {
		return err
	}
	nad, err := r.attachment(ctx, s)
	if err != nil || nad == nil || nad.Labels[netv1.LabelOwnerUID] != string(owner.UID) {
		return err
	}
	if err := r.client.Delete(ctx, nad); !k8serrors.IsNotFound(err) {
		return err
	}
	return nil
}
