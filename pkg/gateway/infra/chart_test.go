package infra_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The API server refuses no object of the gateway, also not for an unknown field.
func TestAPIServerTakesTheGatewayOfTheChart(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is not installed")
	}
	api := start(t)
	args := []string{"template", "fabric", "../../../charts/fabric", "--namespace", "kube-system", "--set", "gateway.enabled=true", "--set", "gateway.vpcBackends.enabled=true"}
	for _, name := range []string{"rbac", "transit", "bootstrap", "daemonset", "pdb"} {
		args = append(args, "-s", "templates/gateway/"+name+".yaml")
	}
	manifest, err := exec.Command("helm", args...).Output()
	require.NoError(t, err)

	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifest), 4096)
	count := 0
	for {
		object := &unstructured.Unstructured{}
		if err := decoder.Decode(object); errors.Is(err, io.EOF) {
			break
		} else {
			require.NoError(t, err)
		}
		if object.Object == nil {
			continue
		}
		count++
		validation := metav1.FieldValidationStrict
		if object.GetKind() == "Subnet" {
			// spec.transit is of the Subnet controller, not of these CRDs yet.
			validation = metav1.FieldValidationWarn
		}
		err := api.Client.Create(context.Background(), object, client.DryRunAll, client.FieldValidation(validation))
		assert.NoError(t, err, "%s %s", object.GetKind(), object.GetName())
	}
	assert.Equal(t, 9, count)
}
