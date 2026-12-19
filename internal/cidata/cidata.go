// Package cidata builds the small "cidata" volume Talos reads its network
// settings from on the nocloud platform. A VM needs it when its primary NIC has
// a static address: the node has to reach Omni before Omni can send it any
// machine config.
package cidata

import (
	"bytes"
	"errors"
	"fmt"
	"net/netip"

	"gopkg.in/yaml.v3"
)

// VolumeLabel is the label Talos looks for.
const VolumeLabel = "cidata"

// Interface is the static configuration of one NIC, found by its MAC address.
type Interface struct {
	MAC         string
	Address     netip.Prefix
	Gateway     netip.Addr
	Nameservers []netip.Addr
}

type networkConfig struct {
	Version   int                 `yaml:"version"`
	Ethernets map[string]ethernet `yaml:"ethernets"`
}

type ethernet struct {
	Match struct {
		MACAddress string `yaml:"macaddress"`
	} `yaml:"match"`
	Addresses   []string `yaml:"addresses"`
	Gateway4    string   `yaml:"gateway4,omitempty"`
	Nameservers *struct {
		Addresses []string `yaml:"addresses"`
	} `yaml:"nameservers,omitempty"`
}

// Build returns an ISO image with the network settings of a machine.
//
// There is deliberately no hostname in it: Omni and Talos name the nodes, and a
// platform hostname would take precedence over the one Talos generates.
func Build(instanceID string, interfaces []Interface) ([]byte, error) {
	if instanceID == "" {
		return nil, errors.New("cidata: the instance ID is empty")
	}

	if len(interfaces) == 0 {
		return nil, errors.New("cidata: no interfaces to configure")
	}

	metaData, err := yaml.Marshal(map[string]string{"instance-id": instanceID})
	if err != nil {
		return nil, fmt.Errorf("cidata: encode meta-data: %w", err)
	}

	network, err := encodeNetworkConfig(interfaces)
	if err != nil {
		return nil, err
	}

	return buildISO(VolumeLabel, []isoFile{
		{name: "meta-data", data: metaData},
		{name: "network-config", data: network},
	})
}

func encodeNetworkConfig(interfaces []Interface) ([]byte, error) {
	cfg := networkConfig{Version: 2, Ethernets: make(map[string]ethernet, len(interfaces))}

	for i, iface := range interfaces {
		if iface.MAC == "" {
			return nil, fmt.Errorf("cidata: interface %d has no MAC address", i)
		}

		if !iface.Address.IsValid() {
			return nil, fmt.Errorf("cidata: interface %d has no address", i)
		}

		var eth ethernet

		eth.Match.MACAddress = iface.MAC
		eth.Addresses = []string{iface.Address.String()}

		if iface.Gateway.IsValid() {
			eth.Gateway4 = iface.Gateway.String()
		}

		if len(iface.Nameservers) > 0 {
			eth.Nameservers = &struct {
				Addresses []string `yaml:"addresses"`
			}{}

			for _, ns := range iface.Nameservers {
				eth.Nameservers.Addresses = append(eth.Nameservers.Addresses, ns.String())
			}
		}

		cfg.Ethernets[fmt.Sprintf("nic%d", i)] = eth
	}

	var buf bytes.Buffer

	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)

	if err := enc.Encode(cfg); err != nil {
		return nil, fmt.Errorf("cidata: encode network-config: %w", err)
	}

	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("cidata: encode network-config: %w", err)
	}

	return buf.Bytes(), nil
}
