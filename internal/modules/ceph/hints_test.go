package ceph

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/PNT-Data-Center/omnibusmcp/internal/config"
	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

var _ registry.Hinter = (*Module)(nil)

func TestHints(t *testing.T) {
	auto := config.Ceph{Cluster: config.CephClusterAuto}
	check := func(name string, s site, want, not []string) {
		t.Helper()
		got := strings.Join(s.hints(), "\n")
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: missing %q in:\n%s", name, w, got)
			}
		}
		for _, w := range not {
			if strings.Contains(got, w) {
				t.Errorf("%s: unexpected %q in:\n%s", name, w, got)
			}
		}
	}

	root := fakeHost(t)
	conf := filepath.Join(varLibCeph, testFSID, "osd.1", "config")
	write(t, conf, "[global]\n\tfsid = "+testFSID+"\n")
	check("cephadm, no key", discover(auto, cliOK),
		[]string{"1. create the read-only key", keyCommand(keyFile), "2. copy the file", "3. restart"},
		[]string{"ceph-common", "ceph.conf", "/etc/pve"})
	check("cephadm, no key and no command", discover(auto, cliMissing),
		[]string{"1. install the ceph command", "2. create the read-only key", "4. restart"}, nil)
	own := filepath.Join(root, "own.keyring")
	s := discover(config.Ceph{Cluster: config.CephClusterAuto, Keyring: own}, cliOK)
	check("configured key missing", s, []string{"key in " + own}, []string{"get-or-create"})
	if !strings.Contains(s.LocalReason, own) {
		t.Errorf("configured key missing: %s", s.LocalReason)
	}

	write(t, filepath.Join(root, "etc/omnibusmcp/ceph.client.omnibusmcp.keyring"), "")
	check("key without the command", discover(auto, cliMissing), []string{"1. install the ceph command", "2. restart"}, []string{"get-or-create"})
	if h := discover(auto, cliOK).hints(); h != nil {
		t.Errorf("cluster view works, hints: %q", h)
	}
}

func TestHintsPVE(t *testing.T) {
	fakeHost(t)
	write(t, pveConf, "[global]\n\tfsid = "+testFSID+"\n")
	got := strings.Join(discover(config.Ceph{Cluster: config.CephClusterAuto, Conf: pveConf}, cliOK).hints(), "\n")
	if !strings.Contains(got, keyCommand(pveKeyFile)) || strings.Contains(got, "copy") || strings.Contains(got, keyFile) {
		t.Errorf("Proxmox VE needs no copying:\n%s", got)
	}
}

func TestHintsClusterViewOff(t *testing.T) {
	cfg := config.Default()
	cfg.Ceph.Cluster = config.CephClusterOff
	if h := New().Hints(&registry.Env{Cfg: cfg}); h != nil {
		t.Errorf("the view is off by choice, hints: %q", h)
	}
}
