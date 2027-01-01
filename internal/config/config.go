// Package config loads and validates the OmnibusMCP configuration file.
package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/PNT-Data-Center/omnibusmcp/internal/tier"
)

// Default filesystem locations.
const (
	DefaultPath      = "/etc/omnibusmcp/config.yaml"
	DefaultTokenFile = "/etc/omnibusmcp/token"
	DefaultAuditLog  = "/var/log/omnibusmcp/audit.log"
	DefaultListen    = "127.0.0.1:8765"
	// ModulesAuto enables every module whose presence is detected on the host.
	ModulesAuto = "auto"
)

// Config is the top-level configuration.
type Config struct {
	// Listen is the host:port of the HTTP endpoint.
	Listen string `yaml:"listen"`
	// Tier is the permission level (see package tier).
	Tier tier.Tier `yaml:"tier"`
	// Modules lists enabled modules, or ["auto"] for detection.
	// The base "linux" module is always enabled.
	Modules []string `yaml:"modules"`
	// TokenFile holds the Bearer token clients must present.
	TokenFile string `yaml:"token_file"`
	TLS       TLS    `yaml:"tls"`
	// AllowInsecureRemote permits a non-loopback listener without TLS.
	AllowInsecureRemote bool `yaml:"allow_insecure_remote"`
	// AuditLog is the JSON-lines audit file; "-" means stderr.
	AuditLog string   `yaml:"audit_log"`
	Limits   Limits   `yaml:"limits"`
	Ceph     Ceph     `yaml:"ceph"`
	Hardware Hardware `yaml:"hardware"`
}

// Hardware configures the hardware module. Each switch is "auto" or
// "false"; "omnibusmcp install" grants the service only the device access
// the enabled parts need.
type Hardware struct {
	// IPMI: read the BMC when the host has one.
	IPMI string `yaml:"ipmi"`
	// SMART: read the health of physical disks with smartctl.
	SMART string `yaml:"smart"`
	// SMARTSysAdmin: grant CAP_SYS_ADMIN where SMART needs it (NVMe health
	// log, disks behind a MegaRAID/PERC controller). It also allows
	// commands that reconfigure the RAID controller; the module never sends
	// them.
	SMARTSysAdmin string `yaml:"smart_sys_admin"`
}

// Hardware switch values.
const (
	HardwareAuto = "auto"
	HardwareOff  = "false"
)

// IPMIEnabled reports whether the hardware module may query the BMC.
func (h Hardware) IPMIEnabled() bool { return h.IPMI != HardwareOff }

// SMARTEnabled reports whether the hardware module may read disk health.
func (h Hardware) SMARTEnabled() bool { return h.SMART != HardwareOff }

// SMARTSysAdminEnabled reports whether SMART may use CAP_SYS_ADMIN.
func (h Hardware) SMARTSysAdminEnabled() bool {
	return h.SMARTEnabled() && h.SMARTSysAdmin != HardwareOff
}

// Ceph configures the ceph module. Empty paths mean the default locations.
type Ceph struct {
	// Conf is the cluster configuration (default: /etc/ceph/ceph.conf,
	// then the config of a cephadm daemon on this host).
	Conf string `yaml:"conf"`
	// Keyring holds the read-only client.omnibusmcp key (default:
	// /etc/omnibusmcp/ceph.client.omnibusmcp.keyring, then
	// /etc/pve/priv/ceph.client.omnibusmcp.keyring).
	Keyring string `yaml:"keyring"`
	// Cluster is "auto" (query the cluster when a key is available) or
	// "false" (only this host's view: daemons, crashes, logs).
	Cluster string `yaml:"cluster"`
	// RGWObjectNames lets rgw_requests list object names when asked to.
	// They are data of S3 clients; false keeps them out of this tool (raw
	// log tools still show them).
	RGWObjectNames bool `yaml:"rgw_object_names"`
	// RGWAdmin lets the rgw_buckets, rgw_placement and rgw_lifecycle tools
	// run a fixed list of radosgw-admin read commands with the key of
	// client.admin found on this host. Off by default.
	RGWAdmin bool `yaml:"rgw_admin"`
}

// Ceph.Cluster values.
const (
	CephClusterAuto = "auto"
	CephClusterOff  = "false"
)

// ClusterView reports whether the ceph module may query the cluster.
func (c Ceph) ClusterView() bool { return c.Cluster != CephClusterOff }

// TLS enables HTTPS when both files are set.
type TLS struct {
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
}

// Enabled reports whether TLS is configured.
func (t TLS) Enabled() bool { return t.CertFile != "" && t.KeyFile != "" }

// CAFile locates the certificate of the server's single-use CA, kept next
// to the server certificate (written by "omnibusmcp tls generate").
func (t TLS) CAFile() string { return filepath.Join(filepath.Dir(t.CertFile), "ca.pem") }

// Limits bound the cost of every command.
type Limits struct {
	CommandTimeout time.Duration `yaml:"command_timeout"`
	HealthTimeout  time.Duration `yaml:"health_timeout"`
	MaxOutputBytes int           `yaml:"max_output_bytes"`
}

// Default returns a configuration with safe defaults.
func Default() *Config {
	return &Config{
		Listen:    DefaultListen,
		Tier:      tier.ReadOnly,
		Modules:   []string{ModulesAuto},
		TokenFile: DefaultTokenFile,
		AuditLog:  DefaultAuditLog,
		Limits: Limits{
			CommandTimeout: 15 * time.Second,
			HealthTimeout:  30 * time.Second,
			MaxOutputBytes: 64 * 1024,
		},
		Ceph:     Ceph{Cluster: CephClusterAuto, RGWObjectNames: true},
		Hardware: Hardware{IPMI: HardwareAuto, SMART: HardwareAuto, SMARTSysAdmin: HardwareAuto},
	}
}

// Load reads path on top of Default. A missing file yields the defaults and
// found=false, so the caller can warn.
func Load(path string) (cfg *Config, found bool, err error) {
	cfg = Default()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, false, cfg.Validate()
	}
	if err != nil {
		return nil, false, err
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, true, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, true, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, true, nil
}

// Validate checks values and cross-field constraints.
func (c *Config) Validate() error {
	if !c.Tier.Valid() {
		return fmt.Errorf("tier %d out of range %d..%d", int(c.Tier), int(tier.Min), int(tier.Max))
	}
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("listen %q: %w", c.Listen, err)
	}
	if (c.TLS.CertFile == "") != (c.TLS.KeyFile == "") {
		return errors.New("tls: cert_file and key_file must be set together")
	}
	if !c.ListenIsLoopback() && !c.TLS.Enabled() && !c.AllowInsecureRemote {
		return fmt.Errorf("listen %q is not loopback: configure tls or set allow_insecure_remote", c.Listen)
	}
	if c.TokenFile == "" {
		return errors.New("token_file must be set")
	}
	if len(c.Modules) == 0 {
		c.Modules = []string{ModulesAuto}
	}
	if c.Limits.CommandTimeout <= 0 || c.Limits.HealthTimeout <= 0 {
		return errors.New("limits: timeouts must be positive")
	}
	if c.Limits.MaxOutputBytes < 1024 {
		return errors.New("limits: max_output_bytes must be >= 1024")
	}
	switch c.Ceph.Cluster {
	case "":
		c.Ceph.Cluster = CephClusterAuto
	case CephClusterAuto, CephClusterOff:
	default:
		return fmt.Errorf("ceph.cluster %q: expected auto or false", c.Ceph.Cluster)
	}
	for name, v := range map[string]*string{"ipmi": &c.Hardware.IPMI, "smart": &c.Hardware.SMART, "smart_sys_admin": &c.Hardware.SMARTSysAdmin} {
		switch *v {
		case "":
			*v = HardwareAuto
		case HardwareAuto, HardwareOff:
		default:
			return fmt.Errorf("hardware.%s %q: expected auto or false", name, *v)
		}
	}
	for name, p := range map[string]string{"ceph.conf": c.Ceph.Conf, "ceph.keyring": c.Ceph.Keyring} {
		if p != "" && !filepath.IsAbs(p) {
			return fmt.Errorf("%s %q: must be an absolute path", name, p)
		}
	}
	return nil
}

// ListenIsLoopback reports whether Listen binds only to a loopback address.
func (c *Config) ListenIsLoopback() bool {
	host, _, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// AutoModules reports whether modules should be detected.
func (c *Config) AutoModules() bool {
	for _, m := range c.Modules {
		if m == ModulesAuto {
			return true
		}
	}
	return false
}
