package provisioner

import (
	"slices"
	"strings"

	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"go.yaml.in/yaml/v4"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/resources"
)

// decodeProviderData reads the MachineClass config of a request into dest.
// Fields left blank in the form count as not set. It is the only place that may
// call UnmarshalProviderData, so that this holds for every field.
//
// Omni does not leave a blank field out: it sends a blank number as NaN, which
// no integer field accepts.
func decodeProviderData(pctx provision.Context[*resources.Machine], dest any) error {
	// A node keeps every value as it was written. Going through a map would
	// change some, such as the name 010 into 8.
	var doc yaml.Node
	if err := pctx.UnmarshalProviderData(&doc); err != nil {
		return err
	}

	dropBlankValues(&doc)

	if len(doc.Content) == 0 {
		return nil
	}

	return doc.Decode(dest)
}

// dropBlankValues removes blank fields and list entries at every level. A list
// entry with fields stays even if all of them are blank, so that validation
// reports what it lacks.
func dropBlankValues(node *yaml.Node) {
	if node.Kind == yaml.MappingNode {
		kept := node.Content[:0]

		for i := 0; i+1 < len(node.Content); i += 2 {
			if !isBlankValue(node.Content[i+1]) {
				kept = append(kept, node.Content[i], node.Content[i+1])
			}
		}

		node.Content = kept
	} else {
		node.Content = slices.DeleteFunc(node.Content, isBlankValue)
	}

	for _, child := range node.Content {
		dropBlankValues(child)
	}
}

func isBlankValue(node *yaml.Node) bool {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}

	if node.Kind != yaml.ScalarNode {
		return false
	}

	switch node.ShortTag() {
	case "!!null":
		return true
	case "!!float":
		return strings.EqualFold(node.Value, ".nan")
	case "!!str":
		return strings.TrimSpace(node.Value) == ""
	default:
		return false
	}
}
