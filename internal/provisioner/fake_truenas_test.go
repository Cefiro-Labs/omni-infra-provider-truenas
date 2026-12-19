package provisioner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/siderolabs/omni/client/pkg/infra"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	infrares "github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"github.com/stretchr/testify/require"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/client"
	"github.com/bearbinary/omni-infra-provider-truenas/internal/resources"
	"github.com/bearbinary/omni-infra-provider-truenas/internal/resources/meta"
)

const testImageID = "image-1"

// fakeTrueNAS keeps VMs, devices, datasets and files in memory, so a test can
// run whole provision steps and look at what is left on the host afterwards.
type fakeTrueNAS struct {
	t  *testing.T
	mu sync.Mutex

	nextID   int
	vms      map[int]client.VM
	requests map[string]map[string]any // last vm.create payload by VM name
	devices  map[int]client.Device
	datasets map[string]map[string]string // path → user properties
	volumes  map[string]int64             // size of the datasets that are zvols
	files    map[string][]byte

	iommu bool
	pci   map[string]any
	usb   map[string]any

	// fail makes the named method return an error. A key may also be
	// "vm.device.create:<dtype>".
	fail map[string]error

	calls []string
}

func newFakeTrueNAS(t *testing.T) *fakeTrueNAS {
	return &fakeTrueNAS{
		t:        t,
		nextID:   100,
		vms:      map[int]client.VM{},
		requests: map[string]map[string]any{},
		devices:  map[int]client.Device{},
		datasets: map[string]map[string]string{"tank/talos-iso": {}},
		volumes:  map[string]int64{},
		files:    map[string][]byte{"/mnt/tank/talos-iso/" + testImageID + ".iso": []byte("talos")},
		iommu:    true,
		fail:     map[string]error{},
	}
}

func (f *fakeTrueNAS) Name() string { return "fake" }
func (f *fakeTrueNAS) Close() error { return nil }

func (f *fakeTrueNAS) UploadFile(_ context.Context, path string, data io.Reader, _ int64) error {
	content, err := io.ReadAll(data)
	if err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, "upload")

	if failure := f.fail["upload"]; failure != nil {
		return failure
	}

	f.files[path] = content

	return nil
}

func (f *fakeTrueNAS) Call(_ context.Context, method string, params, result any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, method)

	if failure := f.fail[method]; failure != nil {
		return failure
	}

	response, err := f.handle(method, raw)
	if err != nil || result == nil {
		return err
	}

	encoded, err := json.Marshal(response)
	if err != nil {
		return err
	}

	return json.Unmarshal(encoded, result)
}

var errNotFound = &client.APIError{Code: client.ErrCodeNotFound, Message: "not found"}

func (f *fakeTrueNAS) handle(method string, raw json.RawMessage) (any, error) {
	switch method {
	case "vm.create":
		return f.createVM(raw)
	case "vm.query":
		return f.queryVMs(raw)
	case "vm.update":
		var id int

		update := struct {
			Description *string `json:"description"`
		}{}

		require.NoError(f.t, json.Unmarshal(raw, &[]any{&id, &update}))

		vm, ok := f.vms[id]
		if !ok {
			return nil, errNotFound
		}

		if update.Description != nil {
			vm.Description = *update.Description
		}

		f.vms[id] = vm

		return vm, nil
	case "vm.start", "vm.stop":
		id := firstParam[int](f.t, raw)

		vm, ok := f.vms[id]
		if !ok {
			return nil, errNotFound
		}

		vm.Status.State = map[string]string{"vm.start": "RUNNING", "vm.stop": "STOPPED"}[method]
		f.vms[id] = vm

		return true, nil
	case "vm.delete":
		id := firstParam[int](f.t, raw)
		if _, ok := f.vms[id]; !ok {
			return nil, errNotFound
		}

		delete(f.vms, id)

		for device, d := range f.devices {
			if d.VM == id {
				delete(f.devices, device)
			}
		}

		return true, nil
	case "vm.device.create":
		return f.createDevice(raw)
	case "vm.device.query":
		devices := make([]client.Device, 0, len(f.devices))
		for _, d := range f.devices {
			devices = append(devices, d)
		}

		return devices, nil
	case "vm.device.iommu_enabled":
		return f.iommu, nil
	case "vm.device.passthrough_device_choices":
		return f.pci, nil
	case "vm.device.usb_passthrough_choices":
		return f.usb, nil
	case "pool.dataset.create":
		var req client.CreateDatasetRequest

		require.NoError(f.t, json.Unmarshal(raw, &req))

		if _, exists := f.datasets[req.Name]; exists {
			return nil, &client.APIError{Code: client.ErrCodeInvalid, Message: "dataset already exists"}
		}

		props := map[string]string{}
		for _, p := range req.UserProperties {
			props[p.Key] = p.Value
		}

		f.datasets[req.Name] = props

		if req.Type == "VOLUME" {
			f.volumes[req.Name] = req.Volsize
		}

		return map[string]any{"id": req.Name}, nil
	case "pool.dataset.delete":
		path := firstParam[string](f.t, raw)
		if _, ok := f.datasets[path]; !ok {
			return nil, errNotFound
		}

		delete(f.datasets, path)
		delete(f.volumes, path)

		for file := range f.files {
			if strings.HasPrefix(file, "/mnt/"+path+"/") {
				delete(f.files, file)
			}
		}

		return true, nil
	case "pool.dataset.query":
		return f.queryDatasets(raw)
	case "pool.query":
		return []map[string]any{{"name": "tank"}}, nil
	case "filesystem.stat":
		content, ok := f.files[firstParam[string](f.t, raw)]
		if !ok {
			return nil, errNotFound
		}

		return client.FileInfo{Size: int64(len(content)), Type: "FILE"}, nil
	case "system.info":
		return map[string]any{"physmem": int64(128) << 30}, nil
	case "interface.query":
		return map[string]any{"aliases": []map[string]any{{"type": "INET", "address": "192.168.1.1", "netmask": 24}}}, nil
	default:
		f.t.Errorf("the fake TrueNAS does not implement %s", method)

		return nil, fmt.Errorf("%s is not implemented", method)
	}
}

func firstParam[T any](t *testing.T, raw json.RawMessage) T {
	var params []json.RawMessage

	require.NoError(t, json.Unmarshal(raw, &params))
	require.NotEmpty(t, params)

	var value T

	require.NoError(t, json.Unmarshal(params[0], &value))

	return value
}

func (f *fakeTrueNAS) createVM(raw json.RawMessage) (any, error) {
	var vm client.VM

	require.NoError(f.t, json.Unmarshal(raw, &vm))

	payload := map[string]any{}
	require.NoError(f.t, json.Unmarshal(raw, &payload))

	f.nextID++
	vm.ID = f.nextID
	vm.Status.State = "STOPPED"
	f.vms[vm.ID] = vm
	f.requests[vm.Name] = payload

	return vm, nil
}

func (f *fakeTrueNAS) createDevice(raw json.RawMessage) (any, error) {
	var req client.AddDeviceRequest

	require.NoError(f.t, json.Unmarshal(raw, &req))

	dtype, _ := req.Attributes["dtype"].(string)

	if failure := f.fail["vm.device.create:"+dtype]; failure != nil {
		return nil, failure
	}

	f.nextID++
	device := client.Device{ID: f.nextID, VM: req.VM, Order: req.Order, Attributes: req.Attributes}
	f.devices[device.ID] = device

	return device, nil
}

// query is the [filters, options] pair of a TrueNAS query.
type query struct {
	filters map[string]any // field → value
	get     bool
}

func parseQuery(t *testing.T, raw json.RawMessage) query {
	q := query{filters: map[string]any{}}

	var params []json.RawMessage
	if json.Unmarshal(raw, &params) != nil || len(params) == 0 {
		return q
	}

	var filters [][]any

	require.NoError(t, json.Unmarshal(params[0], &filters))

	for _, filter := range filters {
		q.filters[filter[0].(string)+filter[1].(string)] = filter[2]
	}

	if len(params) > 1 {
		var options struct {
			Get bool `json:"get"`
		}

		require.NoError(t, json.Unmarshal(params[1], &options))

		q.get = options.Get
	}

	return q
}

func (f *fakeTrueNAS) queryVMs(raw json.RawMessage) (any, error) {
	q := parseQuery(f.t, raw)

	var matches []client.VM

	for _, vm := range f.vms {
		if id, ok := q.filters["id="]; ok && float64(vm.ID) != id {
			continue
		}

		if name, ok := q.filters["name="]; ok && vm.Name != name {
			continue
		}

		if running, ok := q.filters["status.state="]; ok && vm.Status.State != running {
			continue
		}

		matches = append(matches, vm)
	}

	if !q.get {
		return matches, nil
	}

	if len(matches) == 0 {
		return nil, errNotFound
	}

	return matches[0], nil
}

func (f *fakeTrueNAS) queryDatasets(raw json.RawMessage) (any, error) {
	q := parseQuery(f.t, raw)

	matches := []map[string]any{}

	for path, props := range f.datasets {
		if id, ok := q.filters["id="]; ok && path != id {
			continue
		}

		if suffix, ok := q.filters["id$"]; ok && !strings.HasSuffix(path, suffix.(string)) {
			continue
		}

		size, isVolume := f.volumes[path]

		if kind, ok := q.filters["type="]; ok && isVolume != (kind == "VOLUME") {
			continue
		}

		user := map[string]any{}
		for key, value := range props {
			user[key] = map[string]any{"value": value}
		}

		matches = append(matches, map[string]any{
			"id": path, "user_properties": user, "volsize": map[string]any{"parsed": size},
		})
	}

	if !q.get {
		return matches, nil
	}

	if len(matches) == 0 {
		// The pool itself, asked for its free space.
		return map[string]any{"available": map[string]any{"parsed": int64(1) << 42}}, nil
	}

	return matches[0], nil
}

// devicesOf returns the devices of a VM in the order they were attached.
func (f *fakeTrueNAS) devicesOf(vmID int) []client.Device {
	var devices []client.Device

	for _, d := range f.devices {
		if d.VM == vmID {
			devices = append(devices, d)
		}
	}

	sort.Slice(devices, func(i, j int) bool { return devices[i].ID < devices[j].ID })

	return devices
}

func (f *fakeTrueNAS) onlyVM() client.VM {
	require.Len(f.t, f.vms, 1)

	for _, vm := range f.vms {
		return vm
	}

	panic("unreachable")
}

func (f *fakeTrueNAS) called(method string) int {
	count := 0

	for _, call := range f.calls {
		if call == method {
			count++
		}
	}

	return count
}

// provisioner returns a provisioner connected to the fake.
func (f *fakeTrueNAS) provisioner(opts ...Option) *Provisioner {
	c := client.NewMockClient(nil)
	client.ReplaceTransport(c, f)

	return NewProvisioner(c, ProviderConfig{
		DefaultPool:             "tank",
		DefaultNetworkInterface: "br0",
		DefaultBootMethod:       "UEFI",
	}, opts...)
}

// patchRecorder is the part of the controller runtime CreateConfigPatch uses.
type patchRecorder struct {
	controller.QRuntime

	patches map[string]string // name → content
	fail    error
}

func (r *patchRecorder) Modify(_ context.Context, res resource.Resource, fn func(resource.Resource) error, _ ...controller.ModifyOption) error {
	if r.fail != nil {
		return r.fail
	}

	if err := fn(res); err != nil {
		return err
	}

	data, err := res.(*infrares.ConfigPatchRequest).TypedSpec().Value.GetUncompressedData()
	if err != nil {
		return err
	}

	defer data.Free()

	r.patches[res.Metadata().ID()] = string(data.Data())

	return nil
}

// testRequest is a MachineRequest being provisioned.
type testRequest struct {
	provision.Context[*resources.Machine]

	request *infrares.MachineRequest
	patches *patchRecorder
}

func newTestMachine(id string) *resources.Machine {
	return resources.NewMachine(infra.ResourceNamespace(meta.ProviderID), id)
}

func newTestRequest(id, talosVersion, setID, providerData string) *testRequest {
	request := infrares.NewMachineRequest(id)
	request.TypedSpec().Value.TalosVersion = talosVersion
	request.TypedSpec().Value.ProviderData = providerData
	request.Metadata().Labels().Set(omni.LabelInfraProviderID, meta.ProviderID)

	if setID != "" {
		request.Metadata().Labels().Set(omni.LabelMachineRequestSet, setID)
	}

	machine := newTestMachine(id)
	machine.TypedSpec().Value.ImageId = testImageID

	patches := &patchRecorder{patches: map[string]string{}}

	return &testRequest{
		Context: provision.NewContext(request, infrares.NewMachineRequestStatus(id), machine,
			provision.ConnectionParams{}, patches, nil),
		request: request,
		patches: patches,
	}
}

func newTestState() state.State {
	return state.WrapCore(inmem.NewState())
}
