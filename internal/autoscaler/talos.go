package autoscaler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"github.com/hayone1/contabo-cloud-controller-manager/internal/contabo"
)

// Talos is what the provider needs from the Talos API and the Image Factory.
type Talos interface {
	// Schematic returns the id of an Image Factory schematic.
	Schematic(ctx context.Context, schematic []byte) (string, error)
	// InMaintenance reports whether Talos at the address waits for a
	// configuration.
	InMaintenance(ctx context.Context, address string) bool
	// Apply sends a configuration to Talos in maintenance mode.
	Apply(ctx context.Context, address string, config []byte) error
	// CanReset reports whether the provider has a talosconfig.
	CanReset() bool
	// Reset erases the system disk and turns the node off.
	Reset(ctx context.Context, address string) error
}

// TalosAPI is the real implementation of Talos.
type TalosAPI struct {
	factoryURL string
	config     *clientconfig.Config // nil without a talosconfig
	http       *http.Client
}

// NewTalosAPI makes a client. talosconfig can be empty. A reset needs a
// talosconfig with the role os:admin.
func NewTalosAPI(factoryURL string, talosconfig []byte) (*TalosAPI, error) {
	t := &TalosAPI{factoryURL: strings.TrimRight(factoryURL, "/"), http: &http.Client{Timeout: 30 * time.Second}}
	if len(bytes.TrimSpace(talosconfig)) > 0 {
		cfg, err := clientconfig.FromBytes(talosconfig)
		if err != nil {
			return nil, fmt.Errorf("talosconfig: %w", err)
		}
		t.config = cfg
	}
	return t, nil
}

// Schematic implements Talos.
func (t *TalosAPI) Schematic(ctx context.Context, schematic []byte) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.factoryURL+"/schematics", bytes.NewReader(schematic))
	if err != nil {
		return "", err
	}
	resp, err := t.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("image factory: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return "", fmt.Errorf("image factory: %w", err)
	}
	var out struct {
		ID string `json:"id"`
	}
	if resp.StatusCode/100 != 2 || json.Unmarshal(body, &out) != nil || out.ID == "" {
		return "", fmt.Errorf("image factory: HTTP %d: %.200s", resp.StatusCode, body)
	}
	return out.ID, nil
}

func (t *TalosAPI) maintenanceClient(ctx context.Context, address string) (*talosclient.Client, error) {
	return talosclient.New(ctx, talosclient.WithMaintenanceMode(address, nil))
}

// InMaintenance implements Talos. A configured node refuses a client without
// a certificate, so only a node in maintenance mode answers.
func (t *TalosAPI) InMaintenance(ctx context.Context, address string) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c, err := t.maintenanceClient(ctx, address)
	if err != nil {
		return false
	}
	defer func() { _ = c.Close() }()
	_, err = c.Version(ctx)
	return err == nil
}

// Apply implements Talos.
func (t *TalosAPI) Apply(ctx context.Context, address string, config []byte) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	c, err := t.maintenanceClient(ctx, address)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	_, err = c.ApplyConfiguration(ctx, &machineapi.ApplyConfigurationRequest{Data: config, Mode: machineapi.ApplyConfigurationRequest_AUTO})
	return err
}

// CanReset implements Talos.
func (t *TalosAPI) CanReset() bool { return t.config != nil }

// Reset implements Talos.
func (t *TalosAPI) Reset(ctx context.Context, address string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c, err := talosclient.New(ctx, talosclient.WithConfig(t.config), talosclient.WithEndpoints(address))
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	return c.ResetGeneric(talosclient.WithNode(ctx, address), &machineapi.ResetRequest{
		Graceful: false,
		Reboot:   false,
		Mode:     machineapi.ResetRequest_SYSTEM_DISK,
	})
}

// schematic describes the Talos image of one server. Contabo has no DHCP, so
// the network settings of the public interface are kernel arguments.
func (c *Config) schematic(i contabo.Instance) ([]byte, error) {
	v4 := i.IPConfig.V4
	if v4.IP == "" || v4.Gateway == "" || v4.NetmaskCIDR <= 0 || v4.NetmaskCIDR > 32 {
		return nil, fmt.Errorf("instance %d has no complete IPv4 settings yet", i.InstanceID)
	}
	dns := append(append([]string{}, c.Install.Nameservers...), "", "")
	mask := net.IP(net.CIDRMask(int(v4.NetmaskCIDR), 32)).String()
	args := append([]string{
		"net.ifnames=0",
		fmt.Sprintf("ip=%s::%s:%s::eth0:off:%s:%s", v4.IP, v4.Gateway, mask, dns[0], dns[1]),
	}, c.Install.KernelArgs...)
	customization := map[string]any{"extraKernelArgs": args}
	if len(c.Install.Extensions) > 0 {
		customization["systemExtensions"] = map[string]any{"officialExtensions": c.Install.Extensions}
	}
	return yaml.Marshal(map[string]any{"customization": customization})
}

// userData starts Talos from memory on the temporary Ubuntu system. Contabo
// stores the user data, so the user data holds no secret.
func (c *Config) userData(schematicID string) string {
	return strings.ReplaceAll(userDataTemplate, "@BASE@",
		fmt.Sprintf("%s/image/%s/%s", strings.TrimRight(c.Install.FactoryURL, "/"), schematicID, c.Install.TalosVersion))
}

const userDataTemplate = `#cloud-config
packages:
  - kexec-tools
write_files:
  - path: /root/start-talos.sh
    permissions: "0700"
    content: |
      #!/bin/bash
      set -euo pipefail
      base=$1
      dir=/dev/shm/talos
      mkdir -p "$dir"
      if ! command -v kexec >/dev/null; then
        export DEBIAN_FRONTEND=noninteractive NEEDRESTART_SUSPEND=1
        apt-get -o DPkg::Lock::Timeout=600 update -qq
        apt-get -o DPkg::Lock::Timeout=600 install -y -qq kexec-tools
      fi
      get() { curl -fsSL --retry 10 --retry-delay 5 --retry-all-errors "$@"; }
      get -o "$dir/vmlinuz" "$base/kernel-amd64"
      get -o "$dir/initramfs.xz" "$base/initramfs-amd64.xz"
      cmdline=$(get "$base/cmdline-metal-amd64")
      kexec -l "$dir/vmlinuz" --initrd="$dir/initramfs.xz" --command-line="$cmdline"
      systemctl kexec
runcmd:
  - [bash, /root/start-talos.sh, "@BASE@"]
`

// machineConfig adds the settings of one node to the worker configuration of
// the cluster.
func (c *Config) machineConfig(base []byte, g *NodeGroup, nodeName, schematicID string, instanceID int64, publicIP string, private netip.Prefix) ([]byte, error) {
	taints := make([]map[string]string, 0, len(g.Taints))
	for _, t := range g.Taints {
		taint := map[string]string{"key": t.Key, "effect": string(t.Effect)}
		if t.Value != "" {
			taint["value"] = t.Value
		}
		taints = append(taints, taint)
	}
	doc := func(kind string, fields map[string]any) map[string]any {
		out := map[string]any{"apiVersion": "v1alpha1", "kind": kind}
		for k, v := range fields {
			out[k] = v
		}
		return out
	}
	patches := []map[string]any{
		{"machine": map[string]any{"certSANs": []string{publicIP, private.Addr().String()}}},
		// HostnameConfig cannot hold a fixed name and automatic names at the
		// same time, so the provider replaces the document.
		doc("HostnameConfig", map[string]any{"$patch": "delete"}),
		doc("HostnameConfig", map[string]any{"hostname": nodeName}),
		doc("LinkConfig", map[string]any{
			"name": c.Install.PrivateInterface, "up": true,
			"addresses": []map[string]string{{"address": private.String()}},
		}),
		doc("KubeNodeConfig", map[string]any{"labels": g.nodeLabels()}),
		doc("KubeletConfig", map[string]any{"config": map[string]any{
			"providerID":         providerID(instanceID),
			"registerWithTaints": taints,
		}}),
		doc("UnattendedInstallConfig", map[string]any{
			"installer":    map[string]string{"image": fmt.Sprintf("%s/%s:%s", c.Install.InstallerImage, schematicID, c.Install.TalosVersion)},
			"provisioning": map[string]any{"diskSelector": map[string]string{"match": fmt.Sprintf("disk.dev_path == %q", c.Install.Disk)}},
		}),
	}
	loaded := make([]configpatcher.Patch, 0, len(patches))
	for _, p := range patches {
		if p["$patch"] == "delete" && !hasDocument(base, p["kind"].(string)) {
			continue
		}
		raw, err := yaml.Marshal(p)
		if err != nil {
			return nil, err
		}
		patch, err := configpatcher.LoadPatch(raw)
		if err != nil {
			return nil, fmt.Errorf("machine configuration: %v: %w", p["kind"], err)
		}
		loaded = append(loaded, patch)
	}
	out, err := configpatcher.Apply(configpatcher.WithBytes(base), loaded)
	if err != nil {
		return nil, fmt.Errorf("machine configuration: %w", err)
	}
	return out.Bytes()
}

func hasDocument(config []byte, kind string) bool {
	for _, line := range strings.Split(string(config), "\n") {
		if strings.TrimRight(line, " \r") == "kind: "+kind {
			return true
		}
	}
	return false
}

func providerID(instanceID int64) string { return fmt.Sprintf("contabo://%d", instanceID) }

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}
