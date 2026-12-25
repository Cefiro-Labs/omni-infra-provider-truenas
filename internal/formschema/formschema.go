// Package formschema fills the machine class form that Omni shows with what
// the TrueNAS host really has: its pools, network interfaces and passthrough
// devices become drop-down lists instead of free text.
//
// Omni also validates machine classes against this schema when they are
// written, so a typo in a pool name is refused there and then instead of
// failing the first machine.
package formschema

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// Choice is one entry of a drop-down list. An empty Title shows the value.
type Choice struct {
	Value string
	Title string
}

// Choices is what can be selected. An empty list leaves the field as free text.
type Choices struct {
	Pools             []string
	NetworkInterfaces []string
	PCIDevices        []Choice
	USBDevices        []Choice
	Extensions        []string

	// Values preselected in the form. Empty keeps the default of the static
	// schema.
	DefaultPool             string
	DefaultVMDataset        string
	DefaultISOPool          string
	DefaultISODataset       string
	DefaultNetworkInterface string
	DefaultBootMethod       string
}

// Render returns the static schema with the choices filled in.
func Render(static string, choices Choices) (string, error) {
	root, err := parseObject([]byte(static))
	if err != nil {
		return "", fmt.Errorf("parse the schema: %w", err)
	}

	steps := []struct {
		path  []string
		apply func(*object) error
	}{
		{[]string{"pool"}, selectFrom(plain(choices.Pools), choices.DefaultPool)},
		{[]string{"vm_dataset"}, selectFrom(nil, choices.DefaultVMDataset)},
		{[]string{"iso_pool"}, selectFrom(plain(choices.Pools), choices.DefaultISOPool)},
		{[]string{"iso_dataset"}, selectFrom(nil, choices.DefaultISODataset)},
		{[]string{"additional_disks", "items", "properties", "pool"}, selectFrom(plain(choices.Pools), "")},
		{[]string{"network_interface"}, selectFrom(plain(choices.NetworkInterfaces), choices.DefaultNetworkInterface)},
		{[]string{"additional_nics", "items", "properties", "network_interface"}, selectFrom(plain(choices.NetworkInterfaces), "")},
		{[]string{"boot_method"}, selectFrom(nil, choices.DefaultBootMethod)},
		{[]string{"extensions", "items"}, selectFrom(plain(choices.Extensions), "")},
		{[]string{"pci_devices", "items"}, selectFrom(choices.PCIDevices, "")},
		{[]string{"usb_devices", "items"}, selectFrom(choices.USBDevices, "")},
	}

	for _, step := range steps {
		if err = root.edit(append([]string{"properties"}, step.path...), step.apply); err != nil {
			return "", err
		}
	}

	raw, err := json.Marshal(root)
	if err != nil {
		return "", fmt.Errorf("write the schema: %w", err)
	}

	return string(raw), nil
}

func plain(values []string) []Choice {
	out := make([]Choice, 0, len(values))
	for _, value := range values {
		out = append(out, Choice{Value: value})
	}

	return out
}

// selectFrom restricts a string field to the choices and preselects one. The
// preselected value has to be one of them, or Omni would refuse the form as it
// opens.
func selectFrom(choices []Choice, preselected string) func(*object) error {
	return func(field *object) error {
		if len(choices) == 0 {
			if preselected == "" {
				return nil
			}

			return field.set("default", preselected)
		}

		var (
			values   = make([]string, 0, len(choices))
			titled   = make([]map[string]string, 0, len(choices))
			hasTitle bool
			found    bool
		)

		for _, choice := range choices {
			title := choice.Title
			if title == "" {
				title = choice.Value
			}

			hasTitle = hasTitle || title != choice.Value
			found = found || choice.Value == preselected

			values = append(values, choice.Value)
			titled = append(titled, map[string]string{"const": choice.Value, "title": title})
		}

		// The pattern only exists to catch typos, which a list rules out.
		field.remove("pattern")

		if found {
			if err := field.set("default", preselected); err != nil {
				return err
			}
		}

		if hasTitle {
			return field.set("oneOf", titled)
		}

		return field.set("enum", values)
	}
}

// object is a JSON object that keeps the order of its keys: Omni shows the
// fields of the form in the order of the schema.
type object struct {
	keys   []string
	values map[string]json.RawMessage
}

func parseObject(raw []byte) (*object, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))

	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil, fmt.Errorf("not a JSON object: %.40s", raw)
	}

	o := &object{values: map[string]json.RawMessage{}}

	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return nil, err
		}

		// Inside an object the decoder only returns strings as keys.
		key, _ := token.(string)

		var value json.RawMessage
		if err = dec.Decode(&value); err != nil {
			return nil, err
		}

		o.keys = append(o.keys, key)
		o.values[key] = value
	}

	// The closing brace. Without it the text was cut short.
	if _, err := dec.Token(); err != nil {
		return nil, err
	}

	return o, nil
}

// MarshalJSON implements json.Marshaler.
func (o *object) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer

	buf.WriteByte('{')

	for i, key := range o.keys {
		if i > 0 {
			buf.WriteByte(',')
		}

		name, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}

		buf.Write(name)
		buf.WriteByte(':')
		buf.Write(o.values[key])
	}

	buf.WriteByte('}')

	return buf.Bytes(), nil
}

func (o *object) set(key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}

	if _, exists := o.values[key]; !exists {
		o.keys = append(o.keys, key)
	}

	o.values[key] = raw

	return nil
}

func (o *object) remove(key string) {
	if _, exists := o.values[key]; !exists {
		return
	}

	delete(o.values, key)

	for i, k := range o.keys {
		if k == key {
			o.keys = append(o.keys[:i], o.keys[i+1:]...)

			return
		}
	}
}

// edit applies a change to the object at path.
func (o *object) edit(path []string, apply func(*object) error) error {
	if len(path) == 0 {
		return apply(o)
	}

	raw, exists := o.values[path[0]]
	if !exists {
		return fmt.Errorf("the schema has no %q", path[0])
	}

	child, err := parseObject(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", path[0], err)
	}

	if err = child.edit(path[1:], apply); err != nil {
		return err
	}

	return o.set(path[0], child)
}
