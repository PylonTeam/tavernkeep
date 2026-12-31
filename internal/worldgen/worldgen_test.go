package worldgen

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

var sample = Options{Name: "Adventure 42", Size: "medium", Difficulty: "expert", Evil: "crimson", Seed: "12345"}

func TestValidate(t *testing.T) {
	for _, name := range []string{"", "..", "../world", "C:\\world", "test.wld", " x", "x ", "world\n1", strings.Repeat("x", 27)} {
		o := sample
		o.Name = name
		if Validate(o) == nil {
			t.Errorf("accepted name %q", name)
		}
	}
	for _, seed := range []string{"\x00", " seed", "x\r\n3", "x\n", "x\t", strings.Repeat("🗺", 20)} {
		o := sample
		o.Seed = seed
		if Validate(o) == nil {
			t.Errorf("accepted seed %q", seed)
		}
	}
	for _, field := range []string{"size", "difficulty", "evil"} {
		o := sample
		switch field {
		case "size":
			o.Size = "tiny"
		case "difficulty":
			o.Difficulty = "4"
		case "evil":
			o.Evil = "corrupt"
		}
		if Validate(o) == nil {
			t.Errorf("invalid %s accepted", field)
		}
	}
	o := sample
	o.Name = strings.Repeat("Å", 26)
	for _, seed := range []string{"", "Pylon world", strings.Repeat("🗺", 19) + "1"} {
		o.Seed = seed
		if err := Validate(o); err != nil {
			t.Error(err)
		}
	}
}

func TestMenu(t *testing.T) {
	for i, size := range []string{"small", "medium", "large"} {
		for j, diff := range []string{"classic", "expert", "master", "journey"} {
			for k, evil := range []string{"random", "corruption", "crimson"} {
				o := Options{"Adventure_4", size, diff, evil, ""}
				if err := Validate(o); err != nil {
					t.Fatal(err)
				}
				want := fmt.Sprintf("n\n%d\n%d\n%d\nAdventure_4\n\n", i+1, j+1, k+1)
				if got := decodeMenu(menu(o)); got != want {
					t.Fatalf("got %q, want %q", got, want)
				}
			}
		}
	}
}

func decodeMenu(data []byte) string {
	if runtime.GOOS != "windows" {
		return string(data)
	}
	words := make([]uint16, len(data)/2)
	_ = binary.Read(bytes.NewReader(data), binary.LittleEndian, words)
	return string(utf16.Decode(words))
}

// Fields exercised by Terraria's v279 header and final completion marker.
// The intervening sections are unrelated to the requested settings.
func sampleWorld() []byte {
	b := new(bytes.Buffer)
	i32 := func(n int32) { _ = binary.Write(b, binary.LittleEndian, n) }
	text := func(s string) { b.WriteByte(byte(len(s))); b.WriteString(s) }
	i32(279)
	b.WriteString("relogic\x02")
	b.Write(make([]byte, 12))
	b.Write([]byte{11, 0})
	i32(159)
	for i := 0; i < 10; i++ {
		i32(int32(400 + i*100))
	}
	b.Write(make([]byte, 159-b.Len()))
	text(sample.Name)
	text(sample.Seed)
	b.Write(make([]byte, 24))
	i32(2244)
	b.Write(make([]byte, 16))
	i32(1800)
	i32(6400)
	i32(1)
	b.Write(make([]byte, 132))
	b.WriteByte(1)
	b.Write(make([]byte, 1300-b.Len()))
	b.WriteByte(1)
	text(sample.Name)
	i32(2244)
	return b.Bytes()
}

func TestWorldVerification(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sample.wld")
	put := func(b []byte) {
		t.Helper()
		if err := os.WriteFile(p, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(sampleWorld())
	for _, wanted := range []Options{sample, {sample.Name, sample.Size, sample.Difficulty, "random", ""}} {
		if err := verifyWorld(p, wanted, sizes[wanted.Size]); err != nil {
			t.Fatal(err)
		}
	}
	for _, other := range []Options{
		{"wrong", "medium", "expert", "crimson", "12345"},
		{sample.Name, "small", "expert", "crimson", "12345"},
		{sample.Name, "medium", "master", "crimson", "12345"},
		{sample.Name, "medium", "expert", "corruption", "12345"},
		{sample.Name, "medium", "expert", "crimson", "12"},
	} {
		if verifyWorld(p, other, sizes[other.Size]) == nil {
			t.Errorf("accepted mismatched world: %+v", other)
		}
	}
	for _, offset := range []int{0, 4, 26, 66, 1300, 1302, len(sampleWorld()) - 1} {
		blob := sampleWorld()
		blob[offset] ^= 0xff
		put(blob)
		if verifyWorld(p, sample, sizes[sample.Size]) == nil {
			t.Errorf("accepted corruption at %d", offset)
		}
	}
	put(sampleWorld()[:1300])
	if verifyWorld(p, sample, sizes[sample.Size]) == nil {
		t.Error("accepted unfinished world")
	}
}

func TestProgressLine(t *testing.T) {
	got, ok := progressLine("12,3% - Making caves - layer 1 - 4.5%", "corruption")
	if !ok || got.Overall != 12.3 || got.Current != 4.5 || got.Message != "Making caves - layer 1" || got.Evil != "corruption" {
		t.Fatal(got)
	}
	for _, line := range []string{"Loading world data: 4%", "100% -  - 0%", "-1% - Bad - 0%", "0% - Bad - 101%",
		"NaN% - Bad - 42%", "11% - Bad\ttext - 40%", "43% - " + strings.Repeat("x", 513) + " - 1%"} {
		if _, ok := progressLine(line, "random"); ok {
			t.Errorf("accepted %q", line)
		}
	}
}

func TestGeneratorFailure(t *testing.T) {
	// Snow and dungeon failure messages from tML 2026.10.3.1. The dedicated
	// server prints the same messages with an ERROR prefix on its console.
	for _, line := range []string{
		"[05:27:51.881] [.NET TP Worker/ERROR] [tML]: A problem was encountered during world generation",
		"[05:28:27.153] [.NET TP Worker/ERROR] [tML]: AtlasGen/AtlasGenPasses : A problem was encountered during world generation",
		"ERROR: A problem was encountered during world generation",
		"Fatal Error",
		"An error occurred while loading Example",
	} {
		if generatorFailure(line) == nil {
			t.Errorf("missed %q", line)
		}
	}
	if generatorFailure("12.2% - Generate Ice Biome - 3.1%") != nil {
		t.Fatal("treated normal progress as a failure")
	}
}

func TestGenerate(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORLDGEN_TEST_SECRET", "private")
	host := Host{Executable: exe, Dir: dir, Args: []string{"-test.run=^TestWorldMenuProcess$", "--", "a prefix argument"}}
	failed := host
	failed.Args = append(slices.Clone(host.Args), "worldgen-error")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	err = Generate(ctx, dir, sample, failed)
	cancel()
	if err == nil || err.Error() != "tModLoader reported a world generation error" {
		t.Fatalf("expected to stop on the console error before timeout, got %v", err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, mode := range []string{"broken", "success", "again"} {
		bad := host
		bad.Args = append(slices.Clone(host.Args), mode)
		var stages []Progress
		err = GeneratePack(ctx, dir, sample, bad, "", func(p Progress) { stages = append(stages, p) })
		if mode == "again" {
			if len(stages) != 0 {
				t.Fatal("started generation in a non-empty directory")
			}
		} else if len(stages) != 2 || stages[0].Message != "Generating large caves" || stages[0].Current != 4.7 || stages[0].Evil != "crimson" || stages[1].Overall != 100 {
			t.Fatalf("bad menu progress: %+v", stages)
		}
		if mode == "success" && err != nil || mode != "success" && err == nil {
			t.Fatalf("%s: %v", mode, err)
		}
		files, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if mode == "broken" {
			if len(files) != 0 {
				t.Fatal("failed generation left files")
			}
		} else if len(files) != 2 || files[0].Name() != sample.Name+".twld" || files[1].Name() != sample.Name+".wld" {
			t.Fatal(files)
		}
	}
	ctx, cancel = context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	host.Args = append(host.Args, "hang")
	if err := Generate(ctx, t.TempDir(), sample, host); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancel: %v", err)
	}
}

// Stand-in for the interactive executable. No shell, tML or network required.
func TestWorldMenuProcess(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 {
		return
	}
	args := os.Args[i+1:]
	if len(args) < 4 || args[0] != "a prefix argument" || os.Getenv("WORLDGEN_TEST_SECRET") != "" {
		t.Fatal("bad command environment")
	}
	temp := args[slices.Index(args, "-tmlsavedirectory")+1]
	if slices.Contains(args, "-world") || !slices.Contains(args, "-nosteam") || args[slices.Index(args, "-steamworkshopfolder")+1] != filepath.Join(temp, "Workshop") {
		t.Fatal("not isolated")
	}
	if args[1] == "hang" {
		time.Sleep(time.Minute)
		return
	}
	if args[1] == "worldgen-error" {
		fmt.Println("ERROR: AtlasGen/AtlasGenPasses : A problem was encountered during world generation")
		fmt.Println("System.InvalidOperationException: private exception details")
		time.Sleep(time.Minute)
		return
	}
	script, err := io.ReadAll(os.Stdin)
	if err != nil || decodeMenu(script) != "n\n2\n2\n3\nAdventure 42\n12345\n" {
		t.Fatal("wrong stdin")
	}
	path := filepath.Join(temp, "Worlds", "Adventure_42")
	if err := os.WriteFile(path+".wld", sampleWorld(), 0600); err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	writer := gzip.NewWriter(&data)
	_, _ = writer.Write([]byte{10, 0, 0, 0})
	_ = writer.Close()
	if args[1] == "broken" {
		data.Truncate(data.Len() - 1)
	}
	if err := os.WriteFile(path+".twld", data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	fmt.Println("7.3% - Generating large caves - 4.7%")
	fmt.Println("1\t\t" + sample.Name)
	time.Sleep(time.Minute)
}
