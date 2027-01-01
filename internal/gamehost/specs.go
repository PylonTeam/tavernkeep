package gamehost

import (
	"fmt"
	"io"
	"io/fs"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Specs are only attached to private host.info snapshots. All names and
// descriptions are authored here. No shell output or device paths reach HTTP.
type SpecGroup struct {
	Title string    `json:"title"`
	Help  string    `json:"help"`
	Rows  []SpecRow `json:"rows"`
}

type SpecRow struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Help  string `json:"help"`
}

type specCache struct {
	mu     sync.Mutex
	at     time.Time
	groups []SpecGroup
}

// The game unit and its data volumes can differ even on the same host.
// Concurrent viewers share a snapshot. No background polling is needed.
func (c *specCache) get(server Server, packs string, limits unitLimits) []SpecGroup {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.at) >= 30*time.Second {
		c.groups = hostSpecs(server, packs, limits)
		c.at = time.Now()
	}
	return c.groups
}

func (g *SpecGroup) add(label, value, help string) {
	if value != "" && len(value) <= 4096 {
		// Avoid retaining all of cpuinfo or the PCI database for a single field.
		g.Rows = append(g.Rows, SpecRow{label, strings.Clone(value), help})
	}
}

// Read only fixed kernel attributes, with optional fields for hosts whose
// firmware, kernel or permissions expose fewer details. An fs.FS also lets
// non-Linux tests exercise the real parsers without using the local machine.
type linuxMachine struct {
	fs.FS
	arch    string
	volumes []volumeInfo
	pciIDs  string
}

type volumeInfo struct {
	roles      []string
	kind       string
	size, free uint64
}

func (m linuxMachine) specs(limits unitLimits) []SpecGroup {
	for _, path := range []string{"usr/share/hwdata/pci.ids", "usr/share/misc/pci.ids", "usr/share/pci.ids"} {
		if m.pciIDs = m.read(path, 4<<20); m.pciIDs != "" {
			m.pciIDs = "\n" + m.pciIDs
			break
		}
	}
	cpu := m.read("proc/cpuinfo", 4<<20)
	first, _, _ := strings.Cut(cpu, "\n\n")
	flags := strings.Fields(field(first, "flags", ":") + " " + field(first, "Features", ":"))
	groups := []SpecGroup{
		m.system(flags), m.processor(cpu, first, flags), m.memory(),
		m.storage(), m.network(), m.limits(limits),
	}
	return slices.DeleteFunc(groups, func(g SpecGroup) bool { return len(g.Rows) == 0 })
}

func (m linuxMachine) read(path string, limit int64) string {
	f, err := m.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (m linuxMachine) attr(path string) string { return m.read(path, 256) }

func (m linuxMachine) paths(pattern string, maxCount int) []string {
	matches, _ := fs.Glob(m.FS, pattern)
	return matches[:min(len(matches), maxCount)]
}

func field(text, name, separator string) string {
	for line := range strings.SplitSeq(text, "\n") {
		if key, val, ok := strings.Cut(line, separator); ok && strings.TrimSpace(key) == name {
			return strings.Trim(strings.TrimSpace(val), "\"'")
		}
	}
	return ""
}

func joinParts(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), " · ")
}

func positive(value string) uint64 {
	if n := counter(value); n != nil {
		return *n
	}
	return 0
}

func capacity(n uint64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	unit := 0
	size := float64(n)
	for size >= 1024 {
		size /= 1024
		unit++
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", size), ".0") + " " + []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}[unit]
}

// Firmware strings often contain generic filler for fields the OEM omitted.
func modelName(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	switch strings.ToLower(value) {
	case "unknown", "none", "n/a", "not specified", "default string", "system product name", "system manufacturer", "base board product name", "to be filled by o.e.m.":
		return ""
	}
	if len(value) > 128 {
		return ""
	}
	return value
}

func (m linuxMachine) system(flags []string) SpecGroup {
	g := SpecGroup{Title: "System", Help: "Operating system and hardware reported by Linux."}
	osRelease := m.read("etc/os-release", 16384)
	if osRelease == "" {
		osRelease = m.read("usr/lib/os-release", 16384)
	}
	g.add("Distribution", field(osRelease, "PRETTY_NAME", "="), "Linux distribution and release installed on the host.")
	g.add("Kernel", m.attr("proc/sys/kernel/osrelease"), "Linux kernel version currently running.")
	g.add("Architecture", m.arch, "Instruction set used by the running kernel.")
	seconds, _, _ := strings.Cut(m.attr("proc/uptime"), ".")
	if n := counter(seconds); n != nil {
		g.add("Host uptime", fmt.Sprintf("%dd %dh %dm", *n/86400, *n/3600%24, *n/60%60), "Time since Linux booted, across game restarts.")
	}
	if loads := strings.Fields(m.attr("proc/loadavg")); len(loads) >= 3 {
		g.add("Load average", strings.Join(loads[:3], " / "), "Tasks running or waiting for CPU or disk I/O, averaged over 1, 5 and 15 minutes.")
	}
	dmi := func(key string) string { return modelName(m.attr("sys/class/dmi/id/" + key)) }
	g.add("Machine", joinParts(dmi("sys_vendor"), dmi("product_name")), "Manufacturer and model supplied by the system firmware.")
	g.add("Motherboard", joinParts(dmi("board_vendor"), dmi("board_name")), "Vendor and model of the system board.")
	g.add("BIOS vendor", dmi("bios_vendor"), "Company that supplied the system firmware.")
	g.add("BIOS version", dmi("bios_version"), "Firmware version reported by the motherboard.")
	g.add("BIOS date", dmi("bios_date"), "Release date of the installed firmware.")
	if hv := m.attr("sys/hypervisor/type"); hv != "" {
		g.add("Hypervisor", hv, "Virtual machine platform identified by Linux.")
	} else if slices.Contains(flags, "hypervisor") {
		g.add("Hypervisor", "Detected", "The CPU reports a virtualized environment.")
	}
	m.graphics(&g)
	return g
}

func (m linuxMachine) processor(cpu, first string, flags []string) SpecGroup {
	g := SpecGroup{Title: "Processor", Help: "CPU layout and capabilities available to Linux."}
	model := modelName(field(first, "model name", ":"))
	if model == "" {
		model = modelName(field(cpu, "Hardware", ":"))
	}
	g.add("Model", model, "Processor model reported by the kernel.")
	g.add("Vendor", field(first, "vendor_id", ":"), "Manufacturer identifier of the first logical CPU.")
	packages := map[string]bool{}
	logical, identified := 0, 0
	threads := map[string]int{}
	for record := range strings.SplitSeq(cpu, "\n\n") {
		if field(record, "processor", ":") == "" {
			continue
		}
		logical++
		socket, core := field(record, "physical id", ":"), field(record, "core id", ":")
		if socket != "" && core != "" {
			identified++
			packages[socket] = true
			threads[socket+"/"+core]++
		}
	}
	if logical > 0 {
		if identified == logical {
			g.add("Sockets", strconv.Itoa(len(packages)), "CPU packages visible to the operating system.")
			g.add("Cores", strconv.Itoa(len(threads)), "Distinct cores across all visible CPU packages.")
			maxThreads := 0
			for _, n := range threads {
				maxThreads = max(n, maxThreads)
			}
			g.add("Threads per core", strconv.Itoa(maxThreads), "Highest number of online hardware threads sharing a core.")
		}
		g.add("Logical CPUs", strconv.Itoa(logical), "Online hardware threads available for scheduling.")
	}
	if nodes := m.paths("sys/devices/system/node/node[0-9]*", 1024); len(nodes) > 0 {
		g.add("NUMA nodes", strconv.Itoa(len(nodes)), "CPU and memory groups with local memory access.")
	}
	const cpu0 = "sys/devices/system/cpu/cpu0/"
	for _, f := range []struct{ path, label, help string }{
		{"base_frequency", "Base clock", "Nominal speed of CPU 0 before boost."},
		{"cpuinfo_min_freq", "Minimum clock", "Lowest frequency supported by CPU 0."},
		{"cpuinfo_max_freq", "Maximum clock", "Highest frequency reported for CPU 0."},
	} {
		if khz := positive(m.attr(cpu0 + "cpufreq/" + f.path)); khz > 0 {
			g.add(f.label, fmt.Sprintf("%.2f GHz", float64(khz)/1e6), f.help)
		}
	}
	mhz, _ := strconv.ParseFloat(field(first, "cpu MHz", ":"), 64)
	if khz := positive(m.attr(cpu0 + "cpufreq/scaling_cur_freq")); khz > 0 {
		mhz = float64(khz) / 1000
	}
	if mhz > 0 && mhz < 100000 {
		g.add("Current clock", fmt.Sprintf("%.2f GHz", mhz/1000), "Latest frequency reported by Linux for the first CPU.")
	}
	g.add("Governor", m.attr(cpu0+"cpufreq/scaling_governor"), "Policy Linux uses to adjust the speed of CPU 0.")
	for _, path := range m.paths(cpu0+"cache/index[0-9]*", 12) {
		level := positive(m.attr(path + "/level"))
		size := positive(strings.TrimSuffix(m.attr(path+"/size"), "K"))
		if level == 0 || size == 0 || size > math.MaxUint64/1024 {
			continue
		}
		kind := map[string]string{"Instruction": " instruction", "Data": " data"}[m.attr(path+"/type")]
		g.add(fmt.Sprintf("L%d%s cache", level, kind), capacity(size*1024), "Cache visible to CPU 0. Other cores may share it.")
	}
	g.add("CPU flags", strings.Join(flags, " "), "Full list of CPU feature flags reported by Linux for the first logical CPU.")
	return g
}

func (m linuxMachine) memory() SpecGroup {
	g := SpecGroup{Title: "Memory", Help: "Host RAM and swap shared by all services."}
	info := m.read("proc/meminfo", 32768)
	for _, f := range []struct{ key, label, help string }{
		{"MemTotal", "Usable RAM", "Physical memory Linux can use after hardware and kernel reservations."},
		{"MemAvailable", "Available RAM", "Estimated RAM available for new work without swapping."},
		{"Cached", "Page cache", "Memory holding cached file data for faster reads."},
		{"SwapTotal", "Total swap", "Configured capacity for pages moved out of RAM."},
		{"SwapFree", "Free swap", "Swap space still available."},
		{"Hugepagesize", "Huge page size", "Size of each default HugeTLB memory page."},
	} {
		value, ok := strings.CutSuffix(field(info, f.key, ":"), " kB")
		if n := counter(value); ok && n != nil && *n <= math.MaxUint64/1024 {
			g.add(f.label, capacity(*n*1024), f.help)
		}
	}
	for i, dir := range m.paths("sys/devices/system/edac/mc/mc[0-9]*/dimm[0-9]*", 64) {
		if mib := positive(m.attr(dir + "/size")); mib > 0 && mib <= math.MaxUint64>>20 {
			label := fmt.Sprintf("DIMM %d", i+1)
			g.add(label+" size", capacity(mib<<20), "Memory module capacity reported by the controller.")
			g.add(label+" type", modelName(m.attr(dir+"/dimm_mem_type")), "Memory technology used by this module.")
			g.add(label+" ECC", modelName(m.attr(dir+"/dimm_edac_mode")), "Error detection and correction mode reported for this module.")
		}
	}
	return g
}

func (m linuxMachine) limits(l unitLimits) SpecGroup {
	g := SpecGroup{Title: "Limits", Help: "Game service limits and kernel settings that affect capacity."}
	limit := func(label, value, help string, size bool) {
		if value == "infinity" {
			value = "Unlimited"
		} else if n := counter(value); n == nil {
			return
		} else if size {
			value = capacity(*n)
		}
		g.add(label, value, help)
	}
	limit("Game memory", l.memory, "Memory ceiling set on this service. Parent groups may impose lower limits.", true)
	limit("Game tasks", l.tasks, "Maximum tasks allowed by the game unit, including threads.", false)
	limit("Open files", l.files, "Hard file descriptor limit per game process, including sockets.", false)
	limit("Memory maps", m.attr("proc/sys/vm/max_map_count"), "Maximum mapped memory regions per process.", false)
	limit("Listen queue", m.attr("proc/sys/net/core/somaxconn"), "Kernel cap on the queue of connections waiting for a service to accept them.", false)
	limit("Swappiness", m.attr("proc/sys/vm/swappiness"), "Higher values favor swapping memory over reclaiming cached file data.", false)
	return g
}

// Only report public vendor and product information. PCI bus coordinates,
// network names (which can encode MAC addresses) and serials stay private.
func (m linuxMachine) adapter(dir string) string {
	vendor := strings.TrimPrefix(m.attr(dir+"/vendor"), "0x")
	device := strings.TrimPrefix(m.attr(dir+"/device"), "0x")
	if len(vendor) != 4 || len(device) != 4 {
		return ""
	}
	name := map[string]string{"10de": "NVIDIA", "1002": "AMD", "8086": "Intel", "1af4": "Virtio", "10ec": "Realtek", "1b36": "Red Hat", "1a03": "ASPEED"}[vendor]
	// The local PCI database groups device names beneath their vendor.
	if _, block, ok := strings.Cut(m.pciIDs, "\n"+vendor+"  "); ok {
		title, lines, _ := strings.Cut(block, "\n")
		if name == "" {
			name = modelName(title)
		}
		for line := range strings.SplitSeq(lines, "\n") {
			if strings.HasPrefix(line, "#") {
				continue
			}
			if !strings.HasPrefix(line, "\t") {
				break
			}
			if product, ok := strings.CutPrefix(line, "\t"+device+"  "); ok {
				return joinParts(name, modelName(product))
			}
		}
	}
	if name == "" {
		name = "PCI " + vendor
	}
	return name + " " + strings.ToUpper(device)
}

func (m linuxMachine) graphics(g *SpecGroup) {
	n := 0
	for _, dir := range m.paths("sys/bus/pci/devices/*", 512) {
		if !strings.HasPrefix(m.attr(dir+"/class"), "0x03") {
			continue
		}
		if name := m.adapter(dir); name != "" {
			n++
			g.add(fmt.Sprintf("Display %d", n), name, "PCI graphics adapter model or public device code.")
		}
	}
}

var diskName = regexp.MustCompile(`^sys/block/(nvme[0-9]+n[0-9]+|[sv]d[a-z]+|xvd[a-z]+|mmcblk[0-9]+)$`)

func (m linuxMachine) storage() SpecGroup {
	g := SpecGroup{Title: "Storage", Help: "Filesystems used by the game and disks visible to Linux."}
	for i, v := range m.volumes {
		label := fmt.Sprintf("Volume %d", i+1)
		g.add(label, strings.Join(v.roles, " / "), "Files kept on the same filesystem.")
		g.add(label+" type", v.kind, "Filesystem format used on this volume.")
		g.add(label+" size", capacity(v.size), "Total capacity of this filesystem.")
		g.add(label+" free", capacity(v.free), "Space available to unprivileged services.")
	}
	n := 0
	for _, dir := range m.paths("sys/block/*", 1024) {
		if !diskName.MatchString(dir) {
			continue
		}
		sectors := positive(m.attr(dir + "/size"))
		if sectors == 0 || sectors > math.MaxUint64/512 {
			continue
		}
		model := modelName(m.attr(dir + "/device/model"))
		medium := map[string]string{"1": "Rotating", "0": "Non-rotating"}[m.attr(dir+"/queue/rotational")]
		if strings.HasPrefix(dir, "sys/block/nvme") {
			medium = "NVMe"
		}
		n++
		label := fmt.Sprintf("Disk %d", n)
		g.add(label+" model", model, "Device model reported by the storage driver.")
		g.add(label+" type", medium, "Interface or rotation type reported by Linux.")
		g.add(label+" size", capacity(sectors*512), "Raw capacity before partitions and formatting.")
		if n >= 32 {
			break
		}
	}
	return g
}

func (m linuxMachine) network() SpecGroup {
	g := SpecGroup{Title: "Network", Help: "Network devices and link settings reported by the host."}
	n := 0
	for _, dir := range m.paths("sys/class/net/*", 128) {
		if dir == "sys/class/net/lo" {
			continue
		}
		if _, err := fs.Stat(m.FS, dir+"/device"); err != nil {
			continue
		}
		n++
		label := fmt.Sprintf("Adapter %d", n)
		name := m.adapter(dir + "/device")
		g.add(label, name, "Network adapter model or public PCI device code.")
		state := map[string]string{"up": "Up", "down": "Down", "dormant": "Dormant", "lowerlayerdown": "Lower link down", "unknown": "Unknown", "testing": "Testing"}[m.attr(dir+"/operstate")]
		g.add(label+" link", state, "Current operational state of this interface.")
		if mbps := positive(m.attr(dir + "/speed")); mbps > 0 && mbps < math.MaxUint32 {
			g.add(label+" speed", fmt.Sprintf("%d Mbps", mbps), "Link speed reported by the adapter. Internet throughput may be lower.")
		}
		g.add(label+" duplex", map[string]string{"full": "Full", "half": "Half"}[m.attr(dir+"/duplex")], "Full duplex allows simultaneous sending and receiving.")
		if mtu := positive(m.attr(dir + "/mtu")); mtu > 0 {
			g.add(label+" MTU", fmt.Sprintf("%d bytes", mtu), "Largest packet the interface can send without fragmentation.")
		}
		if n >= 16 {
			break
		}
	}
	return g
}
