package client

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWireShape_* are call-site shape-pinning tests. They don't assert
// *correctness* of TrueNAS — they assert we send exactly the wire payload
// we believe TrueNAS accepts, with no extra keys and no missing required
// keys.
//
// Rationale: a test using `assert.Contains(params, "\"force\":true")` will
// keep passing after someone adds `force_after_timeout` alongside, because
// the substring still matches. That's how v0.15.1 shipped with
// `{"force": true, "force_after_timeout": true}` on `vm.delete`, which
// TrueNAS rejects with `[EINVAL] options.force_after_timeout: Extra inputs
// are not permitted`. Every v0.15.1 deprovision cycle stopped a VM and
// then failed at delete — VMs ended up stopped-but-not-removed, Omni
// finalizers stuck, and live cluster members got powered off.
//
// These tests pin the payload with `assert.JSONEq` so adding OR removing a
// key trips the assertion. When TrueNAS legitimately adds a new required
// field, update both the call site and the test in the same commit.
//
// Schema-drift workflow: when `make test-integration` fails with a TrueNAS
// EINVAL on a method, update this file to match the new accepted shape,
// then re-run unit tests. Missing coverage here means the offending call
// ships undetected.

func TestWireShape_VMDelete(t *testing.T) {
	captured := captureParams(t, "vm.delete", func(c *Client) {
		require.NoError(t, c.DeleteVM(context.Background(), 42))
	})

	require.Lenf(t, captured, 2, "vm.delete expects positional [id, opts]")

	var id int
	require.NoError(t, json.Unmarshal(captured[0], &id))
	assert.Equal(t, 42, id)

	// vm.delete options: TrueNAS 25.10 accepts only `force` (bool) and
	// `zvols` (bool). Do NOT add `force_after_timeout` — that's a vm.stop
	// option and vm.delete rejects it.
	assert.JSONEq(t, `{"force":true}`, string(captured[1]))
}

func TestWireShape_VMStop_Force(t *testing.T) {
	captured := captureParams(t, "vm.stop", func(c *Client) {
		require.NoError(t, c.StopVM(context.Background(), 42, true))
	})

	require.Lenf(t, captured, 2, "vm.stop expects positional [id, opts]")

	var id int
	require.NoError(t, json.Unmarshal(captured[0], &id))
	assert.Equal(t, 42, id)

	// vm.stop accepts {force, force_after_timeout}. Force-only is what our
	// cleanup path wants — force_after_timeout would keep the API call open
	// for the VM's stop-timeout which defaults to 90s. That's fine on
	// Deprovision but breaks the caller's ctx-cancel semantics.
	assert.JSONEq(t, `{"force":true}`, string(captured[1]))
}

func TestWireShape_VMStop_Graceful(t *testing.T) {
	captured := captureParams(t, "vm.stop", func(c *Client) {
		require.NoError(t, c.StopVM(context.Background(), 42, false))
	})

	require.Lenf(t, captured, 2, "vm.stop expects positional [id, opts]")
	assert.JSONEq(t, `{"force":false}`, string(captured[1]),
		"graceful stop must emit force:false explicitly — omitting the key makes TrueNAS pick its default, which can drift between versions")
}

func TestWireShape_PoolDatasetDelete(t *testing.T) {
	captured := captureParams(t, "pool.dataset.delete", func(c *Client) {
		require.NoError(t, c.DeleteDataset(context.Background(), "default/omni-vms/test"))
	})

	// pool.dataset.delete: [path]. No options object.
	require.Lenf(t, captured, 1, "pool.dataset.delete expects [path]")
	assert.JSONEq(t, `"default/omni-vms/test"`, string(captured[0]))
}

// vm.update is a partial update: any other key here would change a VM that may
// be running.
func TestWireShape_VMUpdate_Description(t *testing.T) {
	captured := captureParams(t, "vm.update", func(c *Client) {
		require.NoError(t, c.SetVMDescription(context.Background(), 42, "done"))
	})

	require.Lenf(t, captured, 2, "vm.update expects positional [id, changes]")
	assert.JSONEq(t, `42`, string(captured[0]))
	assert.JSONEq(t, `{"description":"done"}`, string(captured[1]))
}

// The new vm.create fields have to stay out of the payload when they are not
// used, so machine classes from earlier releases create the same VMs.
func TestWireShape_VMCreate(t *testing.T) {
	base := CreateVMRequest{Name: "vm", VCPUs: 2, Memory: 2048, Bootloader: "UEFI", CPUMode: "HOST-PASSTHROUGH"}

	assert.JSONEq(t, `{
		"name": "vm", "vcpus": 2, "memory": 2048, "bootloader": "UEFI", "autostart": false, "cpu_mode": "HOST-PASSTHROUGH"
	}`, captureObject(t, "vm.create", func(c *Client) {
		_, err := c.CreateVM(context.Background(), base)
		require.NoError(t, err)
	}))

	full := base
	full.Cores, full.Threads, full.CPUSet, full.NodeSet, full.PinVCPUs, full.TrustedPlatformModule = 2, 2, "0-7", "0", true, true

	assert.JSONEq(t, `{
		"name": "vm", "vcpus": 2, "memory": 2048, "bootloader": "UEFI", "autostart": false, "cpu_mode": "HOST-PASSTHROUGH",
		"cores": 2, "threads": 2, "cpuset": "0-7", "nodeset": "0", "pin_vcpus": true, "trusted_platform_module": true
	}`, captureObject(t, "vm.create", func(c *Client) {
		_, err := c.CreateVM(context.Background(), full)
		require.NoError(t, err)
	}))
}

func TestWireShape_VMDeviceCreate(t *testing.T) {
	for _, tt := range []struct {
		name, want string
		add        func(*Client) (*Device, error)
	}{
		{
			name: "disk", want: `{"vm": 42, "order": 1000, "attributes": {"dtype": "DISK", "type": "VIRTIO", "path": "/dev/zvol/tank/a"}}`,
			add: func(c *Client) (*Device, error) {
				return c.AddDiskWithConfig(context.Background(), 42, DiskConfig{ZvolPath: "tank/a", Order: RootDiskOrder})
			},
		},
		{
			name: "disk with I/O type", want: `{"vm": 42, "order": 1000, "attributes": {"dtype": "DISK", "type": "VIRTIO", "path": "/dev/zvol/tank/a", "iotype": "IO_URING"}}`,
			add: func(c *Client) (*Device, error) {
				return c.AddDiskWithConfig(context.Background(), 42, DiskConfig{ZvolPath: "tank/a", Order: RootDiskOrder, IOType: "IO_URING"})
			},
		},
		{
			name: "PCI", want: `{"vm": 42, "attributes": {"dtype": "PCI", "pptdev": "pci_0000_01_00_0"}}`,
			add: func(c *Client) (*Device, error) {
				return c.AddPCIDevice(context.Background(), 42, "pci_0000_01_00_0")
			},
		},
		{
			name: "USB", want: `{"vm": 42, "attributes": {"dtype": "USB", "usb": {"vendor_id": "0x10c4", "product_id": "0xea60"}}}`,
			add: func(c *Client) (*Device, error) {
				return c.AddUSBDevice(context.Background(), 42, "0x10c4", "0xea60")
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.JSONEq(t, tt.want, captureObject(t, "vm.device.create", func(c *Client) {
				_, err := tt.add(c)
				require.NoError(t, err)
			}))
		})
	}
}

// --- helpers ---

// captureObject is captureParams for the methods that get a single object. The
// transport wraps it into the positional array.
func captureObject(t *testing.T, expectedMethod string, fn func(*Client)) string {
	t.Helper()

	var captured string

	fn(NewMockClient(func(method string, params json.RawMessage) (any, error) {
		require.Equal(t, expectedMethod, method)

		captured = string(params)

		return map[string]any{}, nil
	}))

	return captured
}

// captureParams runs `fn` against a mock client that fails the test unless
// exactly one RPC with the expected method name is issued, captures its
// positional `params` array, and returns the array as raw JSON elements.
func captureParams(t *testing.T, expectedMethod string, fn func(*Client)) []json.RawMessage {
	t.Helper()

	var captured []json.RawMessage

	calls := 0

	c := newMockClient(t, func(method string, params json.RawMessage) (any, *jsonRPCError) {
		calls++

		if method != expectedMethod {
			t.Fatalf("unexpected RPC method %q (wanted %q)", method, expectedMethod)
		}

		var arr []json.RawMessage
		require.NoError(t, json.Unmarshal(params, &arr))

		captured = arr

		return true, nil
	})

	fn(c)

	require.Equalf(t, 1, calls, "expected exactly one %q RPC; got %d", expectedMethod, calls)

	return captured
}
