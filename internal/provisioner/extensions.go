package provisioner

import (
	"fmt"
	"os"
	"slices"
	"strings"
)

// allowedExtensions is the vetted set of Talos Image Factory extensions that
// the provider will bake into a schematic without an operator override. The
// list is intentionally conservative: extensions that ship kernel modules,
// setuid binaries, or host-reaching side-effects must be added here before
// operators can use them.
//
// Not allowlisting an extension is not a statement that it is malicious — it
// just means the provider maintainers have not reviewed the supply chain for
// that extension. Operators who know what they're doing can set
// ALLOW_UNSIGNED_EXTENSIONS=true to bypass this gate.
//
// Source: https://github.com/siderolabs/extensions. The names are the ones the
// Image Factory uses, see
// https://factory.talos.dev/version/v1.14.0/extensions/official.
//
// Keep each group sorted alphabetically for easy auditing.
var allowedExtensions = map[string]bool{
	// Container runtimes, image pulling
	"siderolabs/crun":                       true,
	"siderolabs/ecr-credential-provider":    true,
	"siderolabs/gvisor":                     true,
	"siderolabs/harbor-credential-provider": true,
	"siderolabs/kata-containers":            true,
	"siderolabs/soci-snapshotter":           true,
	"siderolabs/spin":                       true,
	"siderolabs/stargz-snapshotter":         true,
	"siderolabs/wasmedge":                   true,
	"siderolabs/youki":                      true,

	// Microcode, firmware and drivers for passed-through devices
	"siderolabs/amd-ucode":          true,
	"siderolabs/bnx2-bnx2x":         true,
	"siderolabs/chelsio-drivers":    true,
	"siderolabs/chelsio-firmware":   true,
	"siderolabs/dvb-cx23885":        true,
	"siderolabs/dvb-m88ds3103":      true,
	"siderolabs/intel-ice-firmware": true,
	"siderolabs/intel-ucode":        true,
	"siderolabs/mei":                true,
	"siderolabs/mellanox-mstflint":  true,
	"siderolabs/qlogic-firmware":    true,
	"siderolabs/realtek-firmware":   true,
	"siderolabs/thunderbolt":        true,
	"siderolabs/uinput":             true,
	"siderolabs/usb-audio-drivers":  true,
	"siderolabs/usb-modem-drivers":  true,
	"siderolabs/v4l-uvc-drivers":    true,
	"siderolabs/xdma-driver":        true,

	// GPU / compute
	"siderolabs/amdgpu":                                    true,
	"siderolabs/gasket-driver":                             true,
	"siderolabs/hailort":                                   true,
	"siderolabs/i915":                                      true,
	"siderolabs/intel-npu":                                 true,
	"siderolabs/nonfree-kmod-nvidia-lts":                   true,
	"siderolabs/nonfree-kmod-nvidia-production":            true,
	"siderolabs/nvidia-container-toolkit-lts":              true,
	"siderolabs/nvidia-container-toolkit-production":       true,
	"siderolabs/nvidia-fabricmanager-lts":                  true,
	"siderolabs/nvidia-fabricmanager-production":           true,
	"siderolabs/nvidia-gdrdrv-device":                      true,
	"siderolabs/nvidia-open-gpu-kernel-modules-lts":        true,
	"siderolabs/nvidia-open-gpu-kernel-modules-production": true,
	"siderolabs/tenstorrent":                               true,
	"siderolabs/xe":                                        true,

	// Filesystems / storage drivers
	"siderolabs/binfmt-misc":         true,
	"siderolabs/btrfs":               true,
	"siderolabs/cachefilesd":         true,
	"siderolabs/drbd":                true,
	"siderolabs/fuse3":               true,
	"siderolabs/iscsi-tools":         true,
	"siderolabs/mdadm":               true,
	"siderolabs/multipath-tools":     true,
	"siderolabs/nfs-utils":           true,
	"siderolabs/nfsd":                true,
	"siderolabs/nfsrahead":           true,
	"siderolabs/nvme-cli":            true,
	"siderolabs/px-fuse":             true,
	"siderolabs/trident-iscsi-tools": true,
	"siderolabs/zfs":                 true,

	// Networking / management
	"siderolabs/bird2":                true,
	"siderolabs/cloudflared":          true,
	"siderolabs/glibc":                true,
	"siderolabs/lldpd":                true,
	"siderolabs/nebula":               true,
	"siderolabs/netbird":              true,
	"siderolabs/newt":                 true,
	"siderolabs/nut-client":           true,
	"siderolabs/qemu-guest-agent":     true,
	"siderolabs/tailscale":            true,
	"siderolabs/util-linux-tools":     true,
	"siderolabs/vmtoolsd-guest-agent": true,
	"siderolabs/xen-guest-agent":      true,
	"siderolabs/zerotier":             true,
}

// formerExtensions are names that earlier releases accepted but that the Image
// Factory does not offer for any current Talos version. They still pass
// validation, so that a machine class using one gets the Image Factory's
// answer instead of being rejected after a provider update, but they are not
// suggested to anyone.
var formerExtensions = map[string]bool{
	"siderolabs/amdgpu-firmware":                true, // now amdgpu
	"siderolabs/bind-tools":                     true,
	"siderolabs/btrfs-progs":                    true, // now btrfs
	"siderolabs/cifs-utils":                     true,
	"siderolabs/dell-firmware":                  true,
	"siderolabs/i915-ucode":                     true, // now i915
	"siderolabs/kernel-samepage-merging":        true,
	"siderolabs/mei-firmware":                   true, // now mei
	"siderolabs/mellanox-firmware":              true, // now mellanox-mstflint
	"siderolabs/nonfree-kmod-nvidia":            true, // now -lts and -production
	"siderolabs/nvidia-container-toolkit":       true, // now -lts and -production
	"siderolabs/nvidia-fabric-manager":          true, // now nvidia-fabricmanager-*
	"siderolabs/nvidia-open-gpu-kernel-modules": true, // now -lts and -production
	"siderolabs/rtl8169-firmware":               true, // now realtek-firmware
	"siderolabs/xe-firmware":                    true, // now xe
}

// SelectableExtensions returns the extensions an operator can add to a machine
// class, sorted. It leaves out the ones every VM gets anyway. It returns nil
// when ALLOW_UNSIGNED_EXTENSIONS lifts the allowlist: then any name goes.
func SelectableExtensions() []string {
	if allowUnsignedExtensions() {
		return nil
	}

	names := make([]string, 0, len(allowedExtensions))

	for name := range allowedExtensions {
		if !slices.Contains(defaultExtensions, name) {
			names = append(names, name)
		}
	}

	slices.Sort(names)

	return names
}

// allowUnsignedExtensions returns true when the operator has opted out of the
// built-in extension allowlist. Intended for operators who publish custom
// schematic IDs or who want to pull in an extension the provider maintainers
// haven't catalogued yet.
func allowUnsignedExtensions() bool {
	v := strings.ToLower(os.Getenv("ALLOW_UNSIGNED_EXTENSIONS"))
	return v == "true" || v == "1" || v == "yes"
}

// validateExtensions returns an error if any entry in extensions is not on
// the built-in allowlist and the operator has not set ALLOW_UNSIGNED_EXTENSIONS.
// Also rejects entries with a clearly malformed name (path traversal, whitespace).
func validateExtensions(extensions []string) error {
	bypass := allowUnsignedExtensions()

	for i, ext := range extensions {
		// Structural sanity: no empty strings, no path-traversal tricks,
		// no whitespace. These must always fail even under the bypass flag.
		if ext == "" {
			return fmt.Errorf("extensions[%d] is empty", i)
		}

		if strings.ContainsAny(ext, " \t\r\n") {
			return fmt.Errorf("extensions[%d] %q contains whitespace", i, ext)
		}

		if strings.Contains(ext, "..") || strings.HasPrefix(ext, "/") || strings.Contains(ext, "//") {
			return fmt.Errorf("extensions[%d] %q contains invalid path characters", i, ext)
		}

		if bypass {
			continue
		}

		if !allowedExtensions[ext] && !formerExtensions[ext] {
			return fmt.Errorf("extensions[%d] %q is not on the provider's allowlist — either choose a vetted extension (see docs/hardening.md) or set ALLOW_UNSIGNED_EXTENSIONS=true to opt into running unreviewed extensions", i, ext)
		}
	}

	return nil
}
