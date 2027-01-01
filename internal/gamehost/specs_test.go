package gamehost

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func mockLinuxSpecs() []SpecGroup {
	files := fstest.MapFS{}
	add := func(path, value string) { files[path] = &fstest.MapFile{Data: []byte(value)} }
	add("etc/os-release", "PRETTY_NAME=\"Debian GNU/Linux 12 (bookworm)\"\nPRIVATE=secret")
	add("proc/sys/kernel/osrelease", "6.1.0-35-amd64")
	add("proc/uptime", "1100290.20 15821654.34")
	add("proc/loadavg", "1.08 1.24 0.94 3/1536 13731")
	add("proc/sys/kernel/hostname", "secret")
	add("sys/class/dmi/id/sys_vendor", "Supermicro")
	add("sys/class/dmi/id/product_name", "Super Server")
	add("sys/class/dmi/id/board_vendor", "Supermicro")
	add("sys/class/dmi/id/board_name", "H12SSL-i")
	add("sys/class/dmi/id/board_serial", "secret")
	add("sys/class/dmi/id/product_uuid", "secret")
	add("sys/class/dmi/id/bios_vendor", "American Megatrends International, LLC.")
	add("sys/class/dmi/id/bios_version", "2.7")
	add("sys/class/dmi/id/bios_date", "10/16/2024")
	add("sys/bus/pci/devices/0000:01:00.0/class", "0x030000")
	add("sys/bus/pci/devices/0000:01:00.0/vendor", "0x1a03")
	add("sys/bus/pci/devices/0000:01:00.0/device", "0x2000")
	add("usr/share/misc/pci.ids", "1a03  ASPEED Technology, Inc.\n\t2000  ASPEED Graphics Family\n8086  Intel Corporation\n\t1533  I210 Gigabit Network Connection")
	cpu := ""
	for i := range 32 {
		cpu += fmt.Sprintf("processor\t: %d\nvendor_id\t: AuthenticAMD\nmodel name\t: AMD EPYC 7313P 16-Core Processor\nphysical id\t: 0\ncore id\t: %d\nflags\t: fpu vme de pse tsc msr pae mce cx8 apic sep mtrr pge mca cmov pat pse36 clflush mmx fxsr sse sse2 ht syscall nx mmxext fxsr_opt pdpe1gb rdtscp lm constant_tsc rep_good nopl nonstop_tsc cpuid extd_apicid aperfmperf pni pclmulqdq monitor ssse3 fma cx16 sse4_1 sse4_2 movbe popcnt aes xsave avx f16c rdrand lahf_lm cmp_legacy svm abm sse4a misalignsse 3dnowprefetch osvw ibs skinit wdt tce topoext perfctr_core perfctr_nb bpext perfctr_llc mwaitx cpb hw_pstate ssbd ibrs ibpb stibp vmmcall fsgsbase bmi1 avx2 smep bmi2 erms invpcid cqm rdt_a rdseed adx smap clflushopt clwb sha_ni xsaveopt xsavec xgetbv1 xsaves\nSerial\t: secret\n\n", i, i/2)
	}
	add("proc/cpuinfo", cpu)
	add("sys/devices/system/node/node0/online", "1")
	const c = "sys/devices/system/cpu/cpu0/"
	add(c+"cpufreq/cpuinfo_min_freq", "1500000")
	add(c+"cpufreq/base_frequency", "3000000")
	add(c+"cpufreq/cpuinfo_max_freq", "3700000")
	add(c+"cpufreq/scaling_cur_freq", "3450000")
	add(c+"cpufreq/scaling_governor", "performance")
	for i, typ := range []string{"Data", "Instruction", "Unified", "Unified"} {
		index := fmt.Sprintf("%scache/index%d/", c, i)
		add(index+"type", typ)
		add(index+"size", []string{"32K", "32K", "512K", "32768K"}[i])
		add(index+"level", []string{"1", "1", "2", "3"}[i])
	}
	add("proc/meminfo", "MemTotal: 65842288 kB\nMemAvailable: 48056320 kB\nCached: 7290880 kB\nSwapTotal: 8388608 kB\nSwapFree: 8388608 kB\nHugepagesize: 2048 kB")
	for i := range 2 {
		d := fmt.Sprintf("sys/devices/system/edac/mc/mc%d/dimm0/", i)
		add(d+"size", "32768")
		add(d+"dimm_mem_type", "Registered-DDR4")
		add(d+"dimm_edac_mode", "SECDED")
	}
	add("sys/block/nvme0n1/device/model", "SAMSUNG MZVL21T0HCLR-00B00")
	add("sys/block/nvme0n1/device/serial", "secret")
	add("sys/block/nvme0n1/size", "1953525168")
	add("sys/block/loop0/size", "1234")
	const nic = "sys/class/net/secret/"
	add(nic+"device/vendor", "0x8086")
	add(nic+"device/device", "0x1533")
	add(nic+"address", "secret")
	add(nic+"operstate", "up")
	add(nic+"speed", "1000")
	add(nic+"duplex", "full")
	add(nic+"mtu", "1500")
	add("proc/sys/vm/max_map_count", "65530")
	add("proc/sys/net/core/somaxconn", "4096")
	add("proc/sys/vm/swappiness", "60")
	m := linuxMachine{FS: files, arch: "x86_64", volumes: []volumeInfo{
		{[]string{"System", "Game", "Worlds", "Mods"}, "XFS", 930 << 30, 563 << 30},
	}}
	return m.specs(unitLimits{"infinity", "76288", "524288"})
}

func TestLinuxSpecs(t *testing.T) {
	groups := mockLinuxSpecs()
	if len(groups) != 6 {
		t.Fatalf("missing groups: %+v", groups)
	}
	got := map[string]string{}
	for i, title := range []string{"System", "Processor", "Memory", "Storage", "Network", "Limits"} {
		if groups[i].Title != title || groups[i].Help == "" || len(groups[i].Rows) == 0 {
			t.Fatal(groups[i])
		}
		for _, r := range groups[i].Rows {
			if r.Label == "" || r.Help == "" || r.Value == "" || got[r.Label] != "" {
				t.Fatal(r)
			}
			got[r.Label] = r.Value
		}
	}
	for label, want := range map[string]string{
		"Sockets": "1", "Cores": "16", "Threads per core": "2", "Logical CPUs": "32",
		"NUMA nodes": "1", "DIMM 2 ECC": "SECDED", "Volume 1 type": "XFS", "Volume 1 free": "563 GiB",
		"Disk 1 type": "NVMe", "Adapter 1 link": "Up", "Adapter 1 duplex": "Full",
	} {
		if got[label] != want {
			t.Errorf("%s = %q, want %q", label, got[label], want)
		}
	}
	raw, _ := json.Marshal(groups)
	for _, want := range []string{"Debian GNU/Linux 12 (bookworm)", "12d 17h 38m", "1.08 / 1.24 / 0.94", "H12SSL-i", "ASPEED Graphics Family", "3.45 GHz", "32 MiB", "Registered-DDR4", "931.5 GiB", "I210 Gigabit", "1000 Mbps", "Unlimited"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, bad := range []string{"secret", "13731", "0000:01:00.0", "loop0", "Disk 2"} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("exposed %q", bad)
		}
	}
}

func TestPartialLinuxSpecs(t *testing.T) {
	m := linuxMachine{FS: fstest.MapFS{}}
	if groups := m.specs(unitLimits{}); len(groups) > 0 {
		t.Fatal(groups)
	}
	m.FS = fstest.MapFS{
		"proc/cpuinfo":                     {Data: []byte("processor: 0\ncpu MHz: 2249.97\nflags: sse2 hypervisor\nSerial: secret")},
		"proc/meminfo":                     {Data: []byte("MemTotal: invalid kB\nSwapTotal: 0 kB")},
		"sys/block/sda/size":               {Data: []byte("18446744073709551614")},
		"sys/class/net/ens3/device/vendor": {Data: []byte("0x1af4")},
		"sys/class/net/ens3/operstate":     {Data: []byte("down")},
		"sys/class/net/ens3/speed":         {Data: []byte("-1")},
		"sys/class/dmi/id/board_name":      {Data: []byte("To be filled by O.E.M.")},
	}
	unit, err := parseUnit("LoadState=loaded\nActiveState=inactive\nMemoryMax=2147483648\nTasksMax=infinity\nLimitNOFILE=unknown\n")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, g := range m.specs(unit.limits) {
		for _, row := range g.Rows {
			got[row.Label] = row.Value
		}
	}
	for label, want := range map[string]string{
		"Current clock": "2.25 GHz", "Hypervisor": "Detected", "Total swap": "0 B",
		"Adapter 1 link": "Down", "Game memory": "2 GiB", "Game tasks": "Unlimited",
		"Open files": "", "Motherboard": "", "Usable RAM": "", "Adapter 1 speed": "", "Cores": "", "Disk 1 size": "",
	} {
		if got[label] != want {
			t.Errorf("%s = %q, want %q", label, got[label], want)
		}
	}
}

func TestHostInfo(t *testing.T) {
	h, s := fixture(t)
	unit := stub(h)
	initial := require(t, h, s.request("read", Status{}))
	cache := &h.servers[s.ID].specs
	if initial.Specs != nil || !cache.at.IsZero() {
		t.Fatal("normal host reads must not sample hardware")
	}
	cache.at = time.Now()
	cache.groups = mockLinuxSpecs()
	info := require(t, h, s.request("info", Status{}))
	if len(info.Specs) != 6 || info.Revision != initial.Revision || info.Selected != initial.Selected || info.State != initial.State || unit.operations() != "" {
		t.Fatal("host.info must return an unchanged status with specs")
	}
	if _, err := h.Apply(s.request("info", initial)); err == nil {
		t.Fatal("accepted edit fields")
	}
	if st := require(t, h, s.request("read", Status{})); st.Specs != nil {
		t.Fatal("leaked cached information")
	}
	cache.at = time.Now().Add(-time.Minute)
	fresh := require(t, h, s.request("info", Status{}))
	if time.Since(cache.at) >= 30*time.Second {
		t.Fatal("expired specs were not refreshed")
	}
	// Linux runs also exercise the real unprivileged uname/statfs calls.
	if runtime.GOOS == "linux" && (len(fresh.Specs) == 0 || fresh.Specs[0].Title != "System") {
		t.Fatal("missing Linux system details")
	}
}
