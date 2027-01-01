package ceph

import (
	"fmt"

	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

const (
	keyFile    = "/etc/omnibusmcp/ceph.client.omnibusmcp.keyring"
	pveKeyFile = "/etc/pve/priv/ceph.client.omnibusmcp.keyring"
)

// keyCommand creates the read-only key and writes it to path. The key is
// created by an administrator, never by OmnibusMCP.
func keyCommand(path string) string {
	return "ceph auth get-or-create " + clientName + " mon 'allow r' mgr 'allow r' -o " + path
}

// keyReason says, on one line, how to add the missing key.
func (s site) keyReason() string {
	r := "no " + clientName + " keyring; to see the cluster from this host, "
	if s.wantKeyring != "" {
		return r + "put the key in " + s.wantKeyring + " (ceph.keyring in the OmnibusMCP configuration)"
	}
	if s.Variant == VariantPVE {
		return r + "on any node of the Proxmox VE cluster run: " + keyCommand(pveKeyFile)
	}
	return r + "on a host with the admin key run: " + keyCommand(keyFile) + " and copy the file here"
}

// Hints implements registry.Hinter: what a host without the cluster view
// lacks and how to add it. A view turned off in the configuration is a
// choice and gives no hint.
func (m *Module) Hints(env *registry.Env) []string {
	if !env.Cfg.Ceph.ClusterView() {
		return nil
	}
	return m.site(env).hints()
}

func (s site) hints() []string {
	if s.Cluster {
		return nil
	}
	if s.unread {
		return []string{"local view only: " + s.LocalReason}
	}
	out := []string{
		"local view only: the cluster tools (ceph_status, ceph_osds, ceph_pools...) are off on this host",
		"Optional: one or two hosts per cluster are enough. To turn them on here:",
	}
	n := 0
	step := func(text string, commands ...string) {
		n++
		out = append(out, fmt.Sprintf("%d. %s", n, text))
		for _, c := range commands {
			out = append(out, "     "+c)
		}
	}
	if !s.CLI {
		step("install the ceph command (package ceph-common)")
	}
	if s.Conf == "" {
		step("add the cluster configuration, /etc/ceph/ceph.conf, or set ceph.conf in the OmnibusMCP configuration")
	}
	if s.Keyring == "" {
		switch {
		case s.wantKeyring != "":
			step("put the " + clientName + " key in " + s.wantKeyring + " (ceph.keyring in the OmnibusMCP configuration)")
		case s.Variant == VariantPVE:
			step("create the read-only key, once per cluster, on any node (/etc/pve is shared by all nodes):", keyCommand(pveKeyFile))
		default:
			step("create the read-only key, once per cluster, on a host with the admin key:",
				"install -d -m 700 /etc/omnibusmcp", "( umask 077; "+keyCommand(keyFile)+" )")
			step("copy the file from that host to the same path here (if the key already exists on another host, only copy it)")
		}
	}
	step("restart the service:", "sudo systemctl restart omnibusmcp")
	return out
}
