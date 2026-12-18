package hardware

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testdata/smbios holds SMBIOS records 16 and 17 as "<type>-<instance>
// <base64 of raw>" lines, the layout of /sys/firmware/dmi/entries, with
// serial numbers and asset tags replaced.
const smbiosData = "testdata/smbios"

// useSMBIOS points the module at the records of a fixture (or of the given
// raw records) and at a meminfo with memTotal kB (none when 0).
func useSMBIOS(t *testing.T, fixture string, raw map[string][]byte, memTotalKB uint64) {
	t.Helper()
	dir := t.TempDir()
	if fixture != "" {
		f, err := os.Open(filepath.Join(smbiosData, fixture))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			name, b64, ok := strings.Cut(sc.Text(), " ")
			if !ok || strings.HasPrefix(name, "#") {
				continue
			}
			b, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				t.Fatal(err)
			}
			if raw == nil {
				raw = map[string][]byte{}
			}
			if _, ok := raw[name]; !ok {
				raw[name] = b
			}
		}
	}
	for name, b := range raw {
		os.MkdirAll(filepath.Join(dir, name), 0o755)
		if err := os.WriteFile(filepath.Join(dir, name, "raw"), b, 0o400); err != nil {
			t.Fatal(err)
		}
	}
	mi := filepath.Join(t.TempDir(), "meminfo")
	if memTotalKB > 0 {
		os.WriteFile(mi, fmt.Appendf(nil, "MemTotal:       %d kB\nMemFree:        1000 kB\n", memTotalKB), 0o644)
	}
	oldDir, oldMI := smbiosDir, meminfoPath
	smbiosDir, meminfoPath = dir, mi
	t.Cleanup(func() { smbiosDir, meminfoPath = oldDir, oldMI })
}

// dimmSpec builds a type 17 record; zero fields are left zero.
type dimmSpec struct {
	length     int // formatted area, default 0x54 (SMBIOS 3.3)
	handle     uint16
	array      uint16
	size       uint16
	extSize    uint32
	formFactor byte
	memType    byte
	detail     uint16
	speed      uint16
	conf       uint16
	rank       byte
	strs       []string // locator, bank, manufacturer, serial, asset tag, part
}

func (s dimmSpec) raw() []byte {
	n := s.length
	if n == 0 {
		n = 0x54
	}
	b := make([]byte, 0x5C)
	b[0], b[1] = 17, byte(n)
	le := binary.LittleEndian
	le.PutUint16(b[2:], s.handle)
	le.PutUint16(b[4:], s.array)
	le.PutUint16(b[0x0C:], s.size)
	b[0x0E] = s.formFactor
	b[0x12] = s.memType
	le.PutUint16(b[0x13:], s.detail)
	le.PutUint16(b[0x15:], s.speed)
	b[0x1B] = s.rank
	le.PutUint32(b[0x1C:], s.extSize)
	le.PutUint16(b[0x20:], s.conf)
	b[0x28] = 3 // DRAM
	// String numbers: locator 0x10, bank 0x11, manufacturer 0x17,
	// serial 0x18, asset tag 0x19, part number 0x1A; "" is no string.
	var strs []string
	for i, off := range []int{0x10, 0x11, 0x17, 0x18, 0x19, 0x1A} {
		if i < len(s.strs) && s.strs[i] != "" {
			strs = append(strs, s.strs[i])
			b[off] = byte(len(strs))
		}
	}
	b = b[:n]
	if len(strs) == 0 {
		return append(b, 0, 0)
	}
	for _, v := range strs {
		b = append(append(b, v...), 0)
	}
	return append(b, 0)
}

// array16 builds a type 16 record.
func array16(handle uint16, use, ecc byte, maxKB uint32, slots uint16) []byte {
	b := make([]byte, 23)
	b[0], b[1] = 16, 23
	binary.LittleEndian.PutUint16(b[2:], handle)
	b[4], b[5], b[6] = 3, use, ecc
	binary.LittleEndian.PutUint32(b[7:], maxKB)
	binary.LittleEndian.PutUint16(b[0x0D:], slots)
	return append(b, 0, 0)
}

// hynixHost is the server from the original question: 8 of 24 slots with
// 16 GB SK Hynix DDR4-2133 RDIMMs of two die revisions.
func hynixHost() map[string][]byte {
	raw := map[string][]byte{"16-0": array16(0x1000, 3, 6, 768<<20, 24)}
	parts := map[string]string{"A3": "HMA42GR7AFR4N-TF", "A4": "HMA42GR7AFR4N-TF"}
	for i := range 24 {
		slot := fmt.Sprintf("%c%d", 'A'+i/12, i%12+1)
		s := dimmSpec{handle: 0x1100 + uint16(i), array: 0x1000, formFactor: 9, memType: 0x1A, detail: 0x80 | 1<<13,
			strs: []string{slot, "Not Specified"}}
		if i%12 < 4 {
			s.size, s.speed, s.conf, s.rank = 16<<10, 2133, 2133, 2
			s.strs = []string{slot, "Not Specified", "00AD00B300AD", fmt.Sprintf("SN%04d", i), "Not Specified", "HMA42GR7MFR4N-TF  "}
			if p, ok := parts[slot]; ok {
				s.strs[5] = p
			}
		}
		raw[fmt.Sprintf("17-%d", i)] = s.raw()
	}
	return raw
}

func TestReadMemoryR740(t *testing.T) {
	useSMBIOS(t, "dell-r740.txt", nil, 1583878892)
	m, err := readMemory()
	if err != nil {
		t.Fatal(err)
	}
	if len(m.DIMMs) != 24 || len(m.installed()) != 24 {
		t.Fatalf("%d slots, %d installed", len(m.DIMMs), len(m.installed()))
	}
	d := m.DIMMs[0]
	want := dimm{Array: 0x1000, Slot: "A1", Installed: true, Size: 64 << 30, Type: "DDR4", Kind: "LRDIMM", Speed: 2400, Conf: 2400,
		Rank: 4, Vendor: "Samsung", Part: "M386A8K40BM1-CRC", Serial: d.Serial}
	if d != want || !strings.HasPrefix(d.Serial, "SN") {
		t.Errorf("A1 = %+v\nwant %+v", d, want)
	}
	if m.DIMMs[23].Slot != "B12" || m.DIMMs[10].Slot != "A11" {
		t.Errorf("slots out of firmware order: %s, %s", m.DIMMs[10].Slot, m.DIMMs[23].Slot)
	}
	if got := m.summary(); got != "1536 GB in 24 of 24 slots (24 × 64 GB DDR4 LRDIMM 2400 MT/s), error correction multi-bit ECC" {
		t.Errorf("summary %q", got)
	}
	if c := m.maxCapacity(); c != 7680<<30 {
		t.Errorf("max capacity %s", fmtBytes(c))
	}
	if n := m.notes(); len(n) != 0 {
		t.Errorf("notes on a uniform host: %q", n)
	}
	out := renderMemory(m, true)
	for _, w := range []string{"Maximum capacity (firmware): 7680 GB", "Seen by the operating system: 1510.5 GB",
		"SLOT  SIZE   TYPE         SPEED      RANK  MANUFACTURER  PART NUMBER       SERIAL NUMBER",
		"A1    64 GB  DDR4 LRDIMM  2400 MT/s  4     Samsung       M386A8K40BM1-CRC  SN", "hardware_events"} {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
	if strings.Contains(out, "Empty slots") || strings.Contains(out, "Notes") || strings.Contains(out, "BANK") {
		t.Errorf("unexpected section:\n%s", out)
	}
}

func TestReadMemoryR720(t *testing.T) {
	useSMBIOS(t, "dell-r720.txt", nil, 32833968)
	m, err := readMemory()
	if err != nil {
		t.Fatal(err)
	}
	if got := m.summary(); got != "32 GB in 3 of 24 slots (2 × 8 GB DDR3 RDIMM 1600 MT/s, 1 × 16 GB DDR3 RDIMM 1600 MT/s), error correction multi-bit ECC" {
		t.Errorf("summary %q", got)
	}
	out := renderMemory(m, false)
	for _, w := range []string{"DIMM_A1  16 GB", "DIMM_B2  8 GB", "Samsung",
		"Empty slots (21): DIMM_A2-DIMM_A12, DIMM_B3-DIMM_B12",
		"Modules of different sizes: 2 × 8 GB, 1 × 16 GB",
		"Different part numbers: 2 × M393B1K70DH0-YK0, 1 × M393B2G70DB0-YK0"} {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
	if strings.Contains(out, "hardware_events") || strings.Contains(out, "operating system sees") {
		t.Errorf("BMC hint without a BMC or false OS note:\n%s", out)
	}
}

func TestReadMemoryQEMU(t *testing.T) {
	useSMBIOS(t, "qemu.txt", nil, 0)
	m, err := readMemory()
	if err != nil {
		t.Fatal(err)
	}
	if got := m.summary(); got != "16 GB in 1 of 1 slots (1 × 16 GB DIMM), error correction multi-bit ECC" {
		t.Errorf("summary %q", got)
	}
	out := renderMemory(m, false)
	if !strings.Contains(out, "DIMM 0  16 GB  DIMM  -      -     QEMU          -            -") || strings.Contains(out, "Seen by") {
		t.Errorf("QEMU output:\n%s", out)
	}
}

func TestHynixHost(t *testing.T) {
	useSMBIOS(t, "", hynixHost(), 131_000_000)
	m, err := readMemory()
	if err != nil {
		t.Fatal(err)
	}
	if got := m.summary(); got != "128 GB in 8 of 24 slots (8 × 16 GB DDR4 RDIMM 2133 MT/s), error correction multi-bit ECC" {
		t.Errorf("summary %q", got)
	}
	out := renderMemory(m, true)
	for _, w := range []string{"Empty slots (16): A5-A12, B5-B12", "SK Hynix", "HMA42GR7MFR4N-TF",
		"Different part numbers: 6 × HMA42GR7MFR4N-TF, 2 × HMA42GR7AFR4N-TF", "Maximum capacity (firmware): 768 GB"} {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
	if n := m.notes(); len(n) != 1 {
		t.Errorf("want the part number note only: %q", n)
	}
}

func TestDIMMFields(t *testing.T) {
	for _, c := range []struct {
		name string
		spec dimmSpec
		want func(dimm) string
		exp  string
	}{
		{"empty", dimmSpec{size: 0, strs: []string{"A1"}}, func(d dimm) string { return fmt.Sprint(d.Installed) }, "false"},
		{"size in KB", dimmSpec{size: 0x8000 | 512, strs: []string{"A1"}}, func(d dimm) string { return fmtBytes(d.Size) }, "512 KB"},
		{"extended size", dimmSpec{size: 0x7FFF, extSize: 128 << 10, strs: []string{"A1"}}, func(d dimm) string { return fmtBytes(d.Size) }, "128 GB"},
		{"unknown size", dimmSpec{size: 0xFFFF, strs: []string{"A1"}}, func(d dimm) string { return fmt.Sprint(d.Installed, d.Size) }, "true 0"},
		{"SMBIOS 2.1 record", dimmSpec{length: 0x15, size: 4096, memType: 0x18, speed: 1600, strs: []string{"DIMM1"}},
			func(d dimm) string {
				return fmt.Sprintf("%s|%d|%s|%d|%s", d.Slot, d.Size>>30, d.Type, d.Speed, d.Vendor)
			}, "DIMM1|4|DDR3|0|"},
		{"no locator", dimmSpec{handle: 0x1105, size: 1024}, func(d dimm) string { return d.Slot }, "handle 0x1105"},
		{"placeholders", dimmSpec{size: 1024, strs: []string{"P1-DIMMA1", "P0_Node0_Channel0_Dimm0", "Manufacturer0", "SerNum0", "AssetTagNum0", "PartNum0"}},
			func(d dimm) string { return fmt.Sprintf("%s|%s|%s|%s", d.Bank, d.Vendor, d.Serial, d.Part) }, "P0_Node0_Channel0_Dimm0|||"},
		{"DDR5 SO-DIMM", dimmSpec{size: 32 << 10, formFactor: 0x0D, memType: 0x22, detail: 1 << 14, strs: []string{"A1"}}, dimm.kind, "DDR5 SO-DIMM"},
		{"UDIMM", dimmSpec{size: 8 << 10, formFactor: 9, memType: 0x1A, detail: 1 << 14, strs: []string{"A1"}}, dimm.kind, "DDR4 UDIMM"},
		{"below rated speed", dimmSpec{size: 1024, speed: 3200, conf: 2933, strs: []string{"A1"}}, dimm.speedText, "2933 MT/s (rated 3200)"},
		{"control characters", dimmSpec{size: 1024, strs: []string{"A1", "", "", "", "", "PN\t1\x1b\xff "}}, func(d dimm) string { return d.Part }, "PN 1 ?"},
	} {
		r, err := parseRecord(c.spec.raw())
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := c.want(parseDIMM(r)); got != c.exp {
			t.Errorf("%s: got %q, want %q", c.name, got, c.exp)
		}
	}
	if _, err := parseRecord([]byte{17, 0x54, 0}); err == nil {
		t.Error("truncated record accepted")
	}
}

func TestMemoryNotes(t *testing.T) {
	raw := map[string][]byte{"16-0": array16(1, 3, 6, 0, 4), "16-1": array16(2, 7, 3, 1<<20, 1)}
	raw["17-0"] = dimmSpec{array: 1, size: 16 << 10, memType: 0x1A, detail: 1 << 13, speed: 2933, conf: 2666, strs: []string{"A1", "", "80CE", "", "", "X1"}}.raw()
	raw["17-1"] = dimmSpec{array: 1, size: 0x7FFF, extSize: 32 << 10, memType: 0x1A, detail: 1 << 15, speed: 2666, conf: 2666, strs: []string{"A2", "", "Kingston", "", "", "X2"}}.raw()
	raw["17-2"] = dimmSpec{array: 1, size: 0, strs: []string{"A3"}}.raw()
	raw["17-3"] = dimmSpec{array: 1, size: 0, strs: []string{"A4"}}.raw()
	// A slot of a non-system array (flash) is left out.
	raw["17-4"] = dimmSpec{array: 2, size: 1024, strs: []string{"FLASH"}}.raw()
	useSMBIOS(t, "", raw, 20<<20) // the system sees 20 of 48 GB
	m, err := readMemory()
	if err != nil {
		t.Fatal(err)
	}
	if len(m.DIMMs) != 4 || len(m.Arrays) != 1 || m.maxCapacity() != 0 {
		t.Fatalf("%d slots, %d arrays, max %d", len(m.DIMMs), len(m.Arrays), m.maxCapacity())
	}
	notes := strings.Join(m.notes(), "\n")
	for _, w := range []string{"different sizes: 1 × 16 GB, 1 × 32 GB", "Different module types: 1 × DDR4 RDIMM, 1 × DDR4 LRDIMM",
		"Different rated speeds: 1 × 2933 MT/s, 1 × 2666 MT/s", "below their rated speed: 1 × 2666 of 2933 MT/s",
		"Different part numbers", "sees 20 GB of 48 GB installed"} {
		if !strings.Contains(notes, w) {
			t.Errorf("notes lack %q:\n%s", w, notes)
		}
	}
	out := renderMemory(m, false)
	if !strings.Contains(out, "Empty slots (2): A3, A4") || strings.Contains(out, "FLASH") || strings.Contains(out, "Maximum capacity") {
		t.Errorf("output:\n%s", out)
	}
}

func TestVendorName(t *testing.T) {
	for in, want := range map[string]string{
		"00AD00B300AD": "SK Hynix", "00CE04B300CE": "Samsung", "002C00B3002C": "Micron", "80CE": "Samsung",
		"0x80AD": "SK Hynix", "CE00000000000000": "Samsung", "9801000000000000": "Kingston", "0198": "Kingston",
		"859B": "Crucial", "Hynix": "Hynix", "Samsung": "Samsung", "00FF00B300FF": "00FF00B300FF", "ABC": "ABC",
	} {
		if got := vendorName(in); got != want {
			t.Errorf("vendorName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCompactSlots(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"A5 A6 A7 A8 B5 B6", "A5-A8, B5, B6"},
		{"DIMM_A2 DIMM_A3 DIMM_A4 DIMM_B1", "DIMM_A2-DIMM_A4, DIMM_B1"},
		{"A1 A3 A4 X", "A1, A3, A4, X"},
		{"CPU1_DIMM_A2 CPU1_DIMM_B2 CPU1_DIMM_C2", "CPU1_DIMM_A2, CPU1_DIMM_B2, CPU1_DIMM_C2"},
	} {
		if got := compactSlots(strings.Fields(c.in)); got != c.want {
			t.Errorf("compactSlots(%s) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestMemoryInOverviewAndTools(t *testing.T) {
	m, env, _ := setup(t, nil)
	useSMBIOS(t, "", hynixHost(), 131_000_000)
	out := m.overviewTool(context.Background(), env)
	if !strings.Contains(out, "Memory: 128 GB in 8 of 24 slots (8 × 16 GB DDR4 RDIMM 2133 MT/s), error correction multi-bit ECC; 1 note(s) and details: hardware_memory\n") {
		t.Errorf("overview:\n%s", out)
	}
	m.s.Memory = hasMemoryRecords()
	var tool bool
	for _, tl := range m.Tools(env) {
		tool = tool || tl.Name == "hardware_memory"
	}
	if !tool {
		t.Error("hardware_memory not registered")
	}
	if out, err := m.memoryTool(env); err != nil || !strings.Contains(out, "hardware_events") {
		t.Errorf("memory tool: %v\n%s", err, out)
	}

	// No records: no line in the overview, an explanation from the tool.
	useSMBIOS(t, "", map[string][]byte{"16-0": array16(1, 3, 6, 0, 0)}, 0)
	if out := m.overviewTool(context.Background(), env); strings.Contains(out, "Memory:") {
		t.Errorf("overview without records:\n%s", out)
	}
	if _, err := m.memoryTool(env); err == nil || !strings.Contains(err.Error(), "no type 17") {
		t.Errorf("tool without records: %v", err)
	}
	if hasMemoryRecords() {
		t.Error("records found where there are none")
	}

	// Unreadable records (the service runs as root; a user may not read them).
	if os.Geteuid() != 0 {
		useSMBIOS(t, "", hynixHost(), 0)
		os.Chmod(filepath.Join(smbiosDir, "17-0", "raw"), 0)
		if out := m.overviewTool(context.Background(), env); !strings.Contains(out, "Memory: cannot read SMBIOS records") {
			t.Errorf("overview with unreadable records:\n%s", out)
		}
	}
}
