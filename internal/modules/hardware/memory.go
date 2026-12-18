package hardware

// Memory modules from the firmware's SMBIOS tables: type 16 records
// describe the memory arrays (slots, maximum capacity, error correction),
// type 17 records one slot each. The kernel publishes every record in
// /sys/firmware/dmi/entries/<type>-<instance>/raw (readable by root); the
// module parses them itself, so dmidecode is not needed.

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/PNT-Data-Center/omnibusmcp/internal/hwdetect"
	"github.com/PNT-Data-Center/omnibusmcp/internal/registry"
)

// smbiosDir holds the SMBIOS records; tests point it elsewhere.
var smbiosDir = hwdetect.SMBIOSEntries

// meminfoPath tells how much memory the kernel sees; tests point it elsewhere.
var meminfoPath = "/proc/meminfo"

// errNoMemoryRecords: the firmware describes no memory slots (some
// virtual machines and ARM boards).
var errNoMemoryRecords = errors.New("the firmware's SMBIOS tables describe no memory modules (no type 17 records)")

// hasMemoryRecords reports whether SMBIOS describes memory slots.
func hasMemoryRecords() bool {
	m, _ := filepath.Glob(filepath.Join(smbiosDir, "17-*"))
	return len(m) > 0
}

// record is one SMBIOS structure: the formatted area and its strings.
type record struct {
	data []byte
	strs []string
}

func parseRecord(raw []byte) (record, error) {
	if len(raw) < 4 || int(raw[1]) < 4 || int(raw[1]) > len(raw) {
		return record{}, errors.New("truncated SMBIOS record")
	}
	n := int(raw[1])
	r := record{data: raw[:n]}
	for rest := raw[n:]; len(rest) > 0 && rest[0] != 0; {
		i := bytes.IndexByte(rest, 0)
		if i < 0 {
			i = len(rest)
		}
		r.strs = append(r.strs, string(rest[:i]))
		rest = rest[min(i+1, len(rest)):]
	}
	return r, nil
}

// The accessors report false for fields beyond the record: older SMBIOS
// versions have shorter records.
func (r record) u8(off int) (byte, bool) {
	if off+1 > len(r.data) {
		return 0, false
	}
	return r.data[off], true
}

func (r record) u16(off int) (uint16, bool) {
	if off+2 > len(r.data) {
		return 0, false
	}
	return binary.LittleEndian.Uint16(r.data[off:]), true
}

func (r record) u32(off int) (uint32, bool) {
	if off+4 > len(r.data) {
		return 0, false
	}
	return binary.LittleEndian.Uint32(r.data[off:]), true
}

func (r record) u64(off int) (uint64, bool) {
	if off+8 > len(r.data) {
		return 0, false
	}
	return binary.LittleEndian.Uint64(r.data[off:]), true
}

// str returns the string the byte at off points to, "" for none. Control
// characters and invalid UTF-8 from the firmware become harmless.
func (r record) str(off int) string {
	i, ok := r.u8(off)
	if !ok || i == 0 || int(i) > len(r.strs) {
		return ""
	}
	s := strings.Map(func(c rune) rune {
		if c < 0x20 || c == 0x7F {
			return ' '
		}
		return c
	}, strings.ToValidUTF8(r.strs[i-1], "?"))
	return strings.TrimSpace(s)
}

// placeholderRe matches the filler firmware puts in unknown fields.
var placeholderRe = regexp.MustCompile(`(?i)^(not specified|unknown|not available|n/a|none|empty|\[empty\]|no dimm|undefined|to be filled by o\.e\.m\.|default string|(manufacturer|sernum|serial|partnum|assettagnum|asset tag)\s*\d*|0+)$`)

// field is str without placeholders.
func (r record) field(off int) string {
	if s := r.str(off); !placeholderRe.MatchString(s) {
		return s
	}
	return ""
}

// memArray is a type 16 record: a group of slots, usually one per board
// or per processor.
type memArray struct {
	Handle uint16
	Use    byte   // 3: system memory
	ECC    byte   // error correction, see eccNames
	Max    uint64 // maximum capacity in bytes, 0 when unknown
}

// dimm is a type 17 record: one slot and the module in it.
type dimm struct {
	Array     uint16
	Slot      string
	Bank      string
	Installed bool
	Size      uint64 // bytes, 0 when unknown
	Type      string // DDR4, DDR5...
	Kind      string // RDIMM, LRDIMM, UDIMM, SO-DIMM...
	Tech      string // NVDIMM or persistent memory, "" for DRAM
	Speed     int    // rated, MT/s
	Conf      int    // configured, MT/s
	Rank      int
	Vendor    string
	Part      string
	Serial    string
}

const sysMemory = 3

func parseArray(r record) memArray {
	a := memArray{}
	a.Handle, _ = r.u16(2)
	a.Use, _ = r.u8(5)
	a.ECC, _ = r.u8(6)
	if v, ok := r.u32(7); ok {
		switch {
		case v == 0x80000000:
			a.Max, _ = r.u64(0x0F)
		default:
			a.Max = uint64(v) * 1024
		}
	}
	return a
}

var memTypes = map[byte]string{
	0x03: "DRAM", 0x0F: "SDRAM", 0x11: "RDRAM", 0x12: "DDR", 0x13: "DDR2", 0x14: "DDR2 FB-DIMM",
	0x18: "DDR3", 0x19: "FBD2", 0x1A: "DDR4", 0x1B: "LPDDR", 0x1C: "LPDDR2", 0x1D: "LPDDR3",
	0x1E: "LPDDR4", 0x1F: "logical non-volatile device", 0x20: "HBM", 0x21: "HBM2", 0x22: "DDR5",
	0x23: "LPDDR5", 0x24: "HBM3",
}

var memTechs = map[byte]string{4: "NVDIMM-N", 5: "NVDIMM-F", 6: "NVDIMM-P", 7: "Intel Optane persistent memory"}

func parseDIMM(r record) dimm {
	d := dimm{Slot: r.str(0x10), Bank: r.field(0x11)}
	d.Array, _ = r.u16(4)
	if d.Slot == "" {
		h, _ := r.u16(2)
		d.Slot = fmt.Sprintf("handle 0x%04X", h)
	}
	switch size, ok := r.u16(0x0C); {
	case !ok || size == 0:
		return d // empty slot
	case size == 0xFFFF:
		// installed, size unknown
	case size == 0x7FFF:
		if ext, ok := r.u32(0x1C); ok {
			d.Size = uint64(ext&0x7FFFFFFF) << 20
		}
	case size&0x8000 != 0:
		d.Size = uint64(size&0x7FFF) << 10
	default:
		d.Size = uint64(size) << 20
	}
	d.Installed = true
	if t, ok := r.u8(0x12); ok {
		d.Type = memTypes[t]
	}
	ff, _ := r.u8(0x0E)
	detail, _ := r.u16(0x13)
	switch {
	case ff == 0x0D:
		d.Kind = "SO-DIMM"
	case detail&(1<<15) != 0:
		d.Kind = "LRDIMM"
	case detail&(1<<13) != 0:
		d.Kind = "RDIMM"
	case detail&(1<<14) != 0:
		d.Kind = "UDIMM"
	case ff == 0x0F:
		d.Kind = "FB-DIMM"
	case ff == 0x11:
		d.Kind = "CAMM"
	case ff == 0x09:
		d.Kind = "DIMM"
	}
	d.Speed = speed(r, 0x15, 0x54)
	d.Conf = speed(r, 0x20, 0x58)
	if a, ok := r.u8(0x1B); ok {
		d.Rank = int(a & 0x0F)
	}
	d.Vendor = vendorName(r.field(0x17))
	d.Serial = r.field(0x18)
	d.Part = r.field(0x1A)
	if t, ok := r.u8(0x28); ok {
		d.Tech = memTechs[t]
	}
	return d
}

// speed reads a speed field; 0xFFFF points to the 32-bit extended field.
func speed(r record, off, ext int) int {
	v, ok := r.u16(off)
	if !ok || v == 0 {
		return 0
	}
	if v == 0xFFFF {
		e, _ := r.u32(ext)
		return int(e & 0x7FFFFFFF)
	}
	return int(v)
}

// jedec names common module makers by JEP106 code: continuation codes
// (bank - 1) in the high byte, the maker's code in the low byte.
var jedec = map[uint16]string{
	0x002C: "Micron", 0x0089: "Intel", 0x00AD: "SK Hynix", 0x00C1: "Infineon", 0x00CE: "Samsung",
	0x00FE: "Elpida", 0x0198: "Kingston", 0x029E: "Corsair", 0x030B: "Nanya", 0x04CB: "A-DATA",
	0x059B: "Crucial",
}

var hexRe = regexp.MustCompile(`^(?i:0x)?([0-9A-Fa-f]{4,})$`)

// vendorName turns a JEDEC code into a maker's name ("00AD00B300AD" from a
// Dell, "80CE" or "CE00000000000000" elsewhere); text and unknown codes
// stay as they are.
func vendorName(s string) string {
	m := hexRe.FindStringSubmatch(s)
	if m == nil || len(m[1])%2 != 0 {
		return s
	}
	b, _ := hex.DecodeString(m[1][:4])
	// The parity bit (0x80) of the continuation count is often kept.
	if n := b[0] & 0x7F; n < 16 {
		if name, ok := jedec[uint16(n)<<8|uint16(b[1])]; ok {
			return name
		}
	}
	if n := b[1] & 0x7F; n < 16 {
		if name, ok := jedec[uint16(n)<<8|uint16(b[0])]; ok {
			return name
		}
	}
	return s
}

// memInfo is what the firmware and the kernel say about memory.
type memInfo struct {
	Arrays   []memArray // system memory arrays
	DIMMs    []dimm     // slots of system memory, in firmware order
	MemTotal uint64     // bytes the kernel manages, 0 when unknown
}

// readMemory reads the SMBIOS memory records and the kernel's MemTotal.
func readMemory() (memInfo, error) {
	var info memInfo
	arrays := map[uint16]memArray{}
	var dimms []dimm
	for _, typ := range []string{"16", "17"} {
		for _, p := range records(typ) {
			raw, err := os.ReadFile(p)
			if err != nil {
				return info, fmt.Errorf("cannot read SMBIOS records: %w", err)
			}
			r, err := parseRecord(raw)
			if err != nil || strconv.Itoa(int(r.data[0])) != typ {
				continue
			}
			if typ == "16" {
				a := parseArray(r)
				arrays[a.Handle] = a
			} else {
				dimms = append(dimms, parseDIMM(r))
			}
		}
	}
	for _, d := range dimms {
		// Slots of other arrays (e.g. a flash or cache array) are not RAM.
		if a, ok := arrays[d.Array]; ok && a.Use != sysMemory {
			continue
		}
		info.DIMMs = append(info.DIMMs, d)
	}
	if len(info.DIMMs) == 0 {
		return info, errNoMemoryRecords
	}
	for _, a := range arrays {
		if a.Use == sysMemory {
			info.Arrays = append(info.Arrays, a)
		}
	}
	sort.Slice(info.Arrays, func(i, j int) bool { return info.Arrays[i].Handle < info.Arrays[j].Handle })
	info.MemTotal = memTotal()
	return info, nil
}

// records lists the raw files of one record type in instance order
// (17-2 before 17-10).
func records(typ string) []string {
	dirs, _ := filepath.Glob(filepath.Join(smbiosDir, typ+"-*"))
	inst := func(p string) int {
		n, _ := strconv.Atoi(strings.TrimPrefix(filepath.Base(p), typ+"-"))
		return n
	}
	sort.Slice(dirs, func(i, j int) bool { return inst(dirs[i]) < inst(dirs[j]) })
	for i := range dirs {
		dirs[i] = filepath.Join(dirs[i], "raw")
	}
	return dirs
}

func memTotal() uint64 {
	b, err := os.ReadFile(meminfoPath)
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			n, _ := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
			return n << 10
		}
	}
	return 0
}

func (m memInfo) installed() []dimm {
	var out []dimm
	for _, d := range m.DIMMs {
		if d.Installed {
			out = append(out, d)
		}
	}
	return out
}

// total sums the sizes; ok is false when a size is unknown.
func (m memInfo) total() (sum uint64, ok bool) {
	ok = true
	for _, d := range m.installed() {
		sum += d.Size
		ok = ok && d.Size > 0
	}
	return sum, ok
}

var eccNames = map[byte]string{1: "other", 2: "unknown", 3: "none", 4: "parity", 5: "single-bit ECC", 6: "multi-bit ECC", 7: "CRC"}

func (m memInfo) ecc() string {
	var names []string
	for _, a := range m.Arrays {
		if n := eccNames[a.ECC]; n != "" && !contains(names, n) {
			names = append(names, n)
		}
	}
	return strings.Join(names, ", ")
}

func (m memInfo) maxCapacity() uint64 {
	var sum uint64
	for _, a := range m.Arrays {
		if a.Max == 0 {
			return 0
		}
		sum += a.Max
	}
	return sum
}

// fmtBytes prints binary sizes the way firmware labels modules: 16 GB.
func fmtBytes(n uint64) string {
	switch {
	case n == 0:
		return "?"
	case n >= 1<<40 && n%(1<<40) == 0:
		return fmt.Sprintf("%d TB", n>>40)
	case n >= 1<<30:
		if n%(1<<30) == 0 {
			return fmt.Sprintf("%d GB", n>>30)
		}
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%d MB", n>>20)
	}
	return fmt.Sprintf("%d KB", n>>10)
}

// kind is "DDR4 RDIMM" and the like.
func (d dimm) kind() string {
	return strings.TrimSpace(strings.Join([]string{d.Type, d.Kind, d.Tech}, " "))
}

func (d dimm) speedText() string {
	switch {
	case d.Conf > 0 && d.Speed > 0 && d.Conf != d.Speed:
		return fmt.Sprintf("%d MT/s (rated %d)", d.Conf, d.Speed)
	case d.Conf > 0:
		return fmt.Sprintf("%d MT/s", d.Conf)
	case d.Speed > 0:
		return fmt.Sprintf("%d MT/s", d.Speed)
	}
	return ""
}

// module describes a module for grouping: "16 GB DDR4 RDIMM 2133 MT/s".
func (d dimm) module() string {
	s := fmtBytes(d.Size)
	if k := d.kind(); k != "" {
		s += " " + k
	}
	if sp := cmp.Or(d.Conf, d.Speed); sp > 0 {
		s += fmt.Sprintf(" %d MT/s", sp)
	}
	return s
}

// counted groups values, most frequent first: "6 × A, 2 × B".
func counted(values []string) []string {
	n := map[string]int{}
	var order []string
	for _, v := range values {
		if n[v] == 0 {
			order = append(order, v)
		}
		n[v]++
	}
	sort.SliceStable(order, func(i, j int) bool { return n[order[i]] > n[order[j]] })
	out := make([]string, len(order))
	for i, v := range order {
		out[i] = fmt.Sprintf("%d × %s", n[v], v)
	}
	return out
}

// summary is the overview line: "128 GB in 8 of 24 slots (8 × 16 GB DDR4
// RDIMM 2133 MT/s), multi-bit ECC".
func (m memInfo) summary() string {
	inst := m.installed()
	var mods []string
	for _, d := range inst {
		mods = append(mods, d.module())
	}
	total, ok := m.total()
	size := fmtBytes(total)
	if !ok {
		size = "at least " + size
		if total == 0 {
			size = "unknown size"
		}
	}
	s := fmt.Sprintf("%s in %d of %d slots", size, len(inst), len(m.DIMMs))
	if len(mods) > 0 {
		s += " (" + strings.Join(counted(mods), ", ") + ")"
	}
	if e := m.ecc(); e != "" {
		s += ", error correction " + e
	}
	return s
}

// notes points out what deserves a look.
func (m memInfo) notes() []string {
	inst := m.installed()
	var notes []string
	distinct := func(get func(dimm) string) []string {
		var vals []string
		seen := map[string]bool{}
		for _, d := range inst {
			v := get(d)
			if v == "" {
				continue
			}
			vals = append(vals, v)
			seen[v] = true
		}
		if len(seen) < 2 {
			return nil
		}
		return counted(vals)
	}
	if v := distinct(func(d dimm) string {
		if d.Size == 0 {
			return ""
		}
		return fmtBytes(d.Size)
	}); v != nil {
		notes = append(notes, "Modules of different sizes: "+strings.Join(v, ", ")+"; check the server's memory population rules (mixed sizes can limit interleaving and bandwidth).")
	}
	if v := distinct(dimm.kind); v != nil {
		notes = append(notes, "Different module types: "+strings.Join(v, ", ")+"; servers usually do not support mixing them (e.g. RDIMM with LRDIMM).")
	}
	if v := distinct(func(d dimm) string {
		if d.Speed == 0 {
			return ""
		}
		return fmt.Sprintf("%d MT/s", d.Speed)
	}); v != nil {
		notes = append(notes, "Different rated speeds: "+strings.Join(v, ", ")+"; all modules run at a common speed, usually the lowest.")
	}
	var slow []string
	for _, d := range inst {
		if d.Conf > 0 && d.Speed > 0 && d.Conf < d.Speed {
			slow = append(slow, fmt.Sprintf("%d of %d MT/s", d.Conf, d.Speed))
		}
	}
	if len(slow) > 0 {
		notes = append(notes, "Modules run below their rated speed: "+strings.Join(counted(slow), ", ")+" (limited by the processor, the number of modules per channel or BIOS settings).")
	}
	if v := distinct(func(d dimm) string { return d.Part }); v != nil {
		notes = append(notes, "Different part numbers: "+strings.Join(v, ", ")+".")
	}
	if total, ok := m.total(); ok && total > 0 && m.MemTotal > 0 && m.MemTotal < total/10*9 {
		notes = append(notes, fmt.Sprintf("The operating system sees %s of %s installed: memory mirroring or sparing in the BIOS, or modules the firmware disabled (look for memory faults in the hardware event log).",
			fmtBytes(m.MemTotal), fmtBytes(total)))
	}
	return notes
}

// slotRe splits a slot name into a prefix and a trailing number.
var slotRe = regexp.MustCompile(`^(.*?)(\d+)$`)

// compactSlots shortens runs of slot names: A5, A6 ... A12 become A5-A12.
func compactSlots(names []string) string {
	var out []string
	for i := 0; i < len(names); {
		j := i
		m := slotRe.FindStringSubmatch(names[i])
		if m != nil {
			n, _ := strconv.Atoi(m[2])
			for j+1 < len(names) {
				next := slotRe.FindStringSubmatch(names[j+1])
				if next == nil || next[1] != m[1] {
					break
				}
				if k, _ := strconv.Atoi(next[2]); k != n+(j+1-i) {
					break
				}
				j++
			}
		}
		switch {
		case j == i:
			out = append(out, names[i])
		case j == i+1:
			out = append(out, names[i], names[j])
		default:
			out = append(out, names[i]+"-"+names[j])
		}
		i = j + 1
	}
	return strings.Join(out, ", ")
}

func renderMemory(m memInfo, ipmiEvents bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Memory: %s\n", m.summary())
	if c := m.maxCapacity(); c > 0 {
		fmt.Fprintf(&b, "Maximum capacity (firmware): %s\n", fmtBytes(c))
	}
	if m.MemTotal > 0 {
		fmt.Fprintf(&b, "Seen by the operating system: %s (MemTotal; firmware and kernel reserve part of it)\n", fmtBytes(m.MemTotal))
	}

	inst := m.installed()
	if len(inst) > 0 {
		banks := false
		for _, d := range inst {
			banks = banks || d.Bank != ""
		}
		b.WriteString("\n")
		tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		head := "SLOT\tSIZE\tTYPE\tSPEED\tRANK\tMANUFACTURER\tPART NUMBER\tSERIAL NUMBER\n"
		if banks {
			head = "SLOT\tBANK\t" + strings.TrimPrefix(head, "SLOT\t")
		}
		fmt.Fprint(tw, head)
		for _, d := range inst {
			rank := "-"
			if d.Rank > 0 {
				rank = strconv.Itoa(d.Rank)
			}
			slot := d.Slot
			if banks {
				slot += "\t" + or(d.Bank, "-")
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", slot, fmtBytes(d.Size), or(d.kind(), "-"), or(d.speedText(), "-"),
				rank, or(d.Vendor, "-"), or(d.Part, "-"), or(d.Serial, "-"))
		}
		tw.Flush()
	}
	var empty []string
	for _, d := range m.DIMMs {
		if !d.Installed {
			empty = append(empty, d.Slot)
		}
	}
	if len(empty) > 0 {
		fmt.Fprintf(&b, "Empty slots (%d): %s\n", len(empty), compactSlots(empty))
	}
	if notes := m.notes(); len(notes) > 0 {
		b.WriteString("\nNotes:\n")
		for _, n := range notes {
			fmt.Fprintf(&b, "- %s\n", n)
		}
	}
	if ipmiEvents {
		b.WriteString("\nMemory errors (ECC) are recorded in the BMC's event log: hardware_events.\n")
	}
	return b.String()
}

// writeMemorySummary is the memory line of hardware_overview.
func writeMemorySummary(b *strings.Builder) {
	m, err := readMemory()
	switch {
	case errors.Is(err, errNoMemoryRecords):
		return
	case err != nil:
		fmt.Fprintf(b, "Memory: %v\n", err)
		return
	}
	more := "details: hardware_memory"
	if n := len(m.notes()); n > 0 {
		more = fmt.Sprintf("%d note(s) and details: hardware_memory", n)
	}
	fmt.Fprintf(b, "Memory: %s; %s\n", m.summary(), more)
}

func (m *Module) memoryTool(env *registry.Env) (string, error) {
	info, err := readMemory()
	if err != nil {
		return "", err
	}
	return renderMemory(info, m.site(env).usable()), nil
}
