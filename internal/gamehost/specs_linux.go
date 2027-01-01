package gamehost

import (
	"os"

	"golang.org/x/sys/unix"
)

func hostSpecs(s Server, packs string, limits unitLimits) []SpecGroup {
	m := linuxMachine{FS: os.DirFS("/")}
	var uname unix.Utsname
	if unix.Uname(&uname) == nil {
		m.arch = unix.ByteSliceToString(uname.Machine[:])
	}

	// Limit capacity checks to known local configuration paths. A single
	// volume often holds Linux, game files, worlds and mod packages.
	seen := map[uint64]int{}
	for _, v := range []struct{ path, label string }{
		{"/", "System"}, {s.Launch.Dir, "Game"}, {s.WorldDir, "Worlds"}, {packs, "Mods"},
	} {
		var st unix.Stat_t
		if v.path == "" || unix.Stat(v.path, &st) != nil {
			continue
		}
		if i, ok := seen[uint64(st.Dev)]; ok {
			m.volumes[i].roles = append(m.volumes[i].roles, v.label)
			continue
		}
		var disk unix.Statfs_t
		if unix.Statfs(v.path, &disk) != nil || disk.Bsize <= 0 || disk.Blocks == 0 {
			continue
		}
		kind := map[uint32]string{
			0xef53: "ext2/3/4", 0x58465342: "XFS", 0x9123683e: "Btrfs",
			0x794c7630: "OverlayFS", 0x01021994: "tmpfs", 0x2fc12fc1: "ZFS",
			0x6969: "NFS", 0xff534d42: "CIFS", 0xf2f52010: "F2FS",
		}[uint32(disk.Type)]
		size := uint64(disk.Bsize)
		seen[uint64(st.Dev)] = len(m.volumes)
		m.volumes = append(m.volumes, volumeInfo{[]string{v.label}, kind, uint64(disk.Blocks) * size, uint64(disk.Bavail) * size})
	}
	return m.specs(limits)
}
