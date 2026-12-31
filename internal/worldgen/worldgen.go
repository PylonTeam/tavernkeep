// Package worldgen creates Terraria 1.4.4.9 worlds using a private
// tModLoader dedicated-server menu. It never selects a world to host.
package worldgen

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// Host is trusted operator configuration. Args contains a literal prefix such
// as ["/opt/tml/tModLoader.dll"] for /usr/bin/dotnet. Use a separate tML
// installation for generation, since tML puts logs in its install directory.
type Host struct {
	Executable string   `json:"executable"`
	Args       []string `json:"args"`
	Dir        string   `json:"dir"`
}

type Options struct {
	Name       string `json:"name"`
	Size       string `json:"size"`
	Difficulty string `json:"difficulty"`
	Evil       string `json:"evil"`
	Seed       string `json:"seed"`
}

// Dedicated menu positions start at 1.
type worldSize struct{ choice, width, height int }

var sizes = map[string]worldSize{
	"small": {1, 4200, 1200}, "medium": {2, 6400, 1800}, "large": {3, 8400, 2400},
	"atlas": {choice: 2}, // AtlasGen replaces the menu size before generation.
}
var difficulties = map[string]int{"classic": 1, "expert": 2, "master": 3, "journey": 4}
var evils = map[string]int{"random": 1, "corruption": 2, "crimson": 3}

func validText(s string, max int) bool {
	return len(s) <= 4*max && utf8.ValidString(s) && strings.TrimSpace(s) == s &&
		strings.IndexFunc(s, unicode.IsControl) < 0 && len(utf16.Encode([]rune(s))) <= max
}

func Validate(o Options) error {
	if sizes[o.Size].choice == 0 || difficulties[o.Difficulty] == 0 || evils[o.Evil] == 0 {
		return errors.New("invalid world size, difficulty or evil")
	}
	if o.Name == "" || !validText(o.Name, 26) || !filepath.IsLocal(o.Name) {
		return errors.New("world name must be 1–26 characters without surrounding spaces")
	}
	for _, r := range o.Name {
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' || r == '_' || r == '-') {
			return errors.New("use letters, digits, spaces, underscores or hyphens in the world name")
		}
	}
	if !validText(o.Seed, 39) {
		return errors.New("seed must be at most 39 characters without surrounding spaces or control characters")
	}
	return nil
}

// Generate requires an existing empty staging directory. Only the verified
// <Name>.wld and <Name>.twld are placed there. The caller publishes the pair.
func Generate(ctx context.Context, directory string, o Options, host Host) error {
	return GeneratePack(ctx, directory, o, host, "", nil)
}

// GeneratePack runs only AtlasGen from the assigned Adventure release.
// An empty packDir selects vanilla generation for other modes.
func GeneratePack(ctx context.Context, directory string, o Options, host Host, packDir string, report func(Progress)) error {
	if err := Validate(o); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if (o.Size == "atlas") != (packDir != "") {
		return errors.New("AtlasGen requires an approved Adventure pack and the AtlasGen size")
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("world staging path must be a directory")
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return errors.New("world staging directory must be empty")
	}
	if host.Executable == "" || host.Dir == "" {
		return errors.New("world generator is not configured")
	}

	temp, err := os.MkdirTemp("", "pylon-world-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	for _, name := range []string{"Workshop", "Mods", "Worlds", "ModConfigs", "Logs"} {
		if err := os.Mkdir(filepath.Join(temp, name), 0700); err != nil {
			return err
		}
	}
	size := sizes[o.Size]
	if packDir == "" {
		if err := os.WriteFile(filepath.Join(temp, "Mods", "enabled.json"), []byte("[]"), 0600); err != nil {
			return err
		}
	} else {
		if err := preparePack(packDir, temp); err != nil {
			return err
		}
		size.width, size.height, err = AtlasGenerationSize(temp)
		if err != nil {
			return err
		}
	}
	if err := generate(ctx, host, temp, o, size, report); err != nil {
		return err
	}
	if packDir != "" {
		if err := verifyAtlasMods(temp); err != nil {
			return err
		}
	}

	// tML can normalize spaces in the filename. The name inside the file is exact.
	worlds := filepath.Join(temp, "Worlds")
	if info, err := os.Lstat(worlds); err != nil || !info.IsDir() {
		return errors.New("missing or invalid generated worlds folder")
	}
	entries, err = os.ReadDir(worlds)
	if err != nil {
		return err
	}
	var base string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".wld") && entry.Type().IsRegular() {
			if base != "" {
				return errors.New("unexpected extra world in generator output")
			}
			base = filepath.Join(worlds, strings.TrimSuffix(entry.Name(), ".wld"))
		}
	}
	if base == "" {
		return errors.New("generator produced no world")
	}
	if err := verifyWorld(base+".wld", o, size); err != nil {
		return fmt.Errorf("verify world: %w", err)
	}
	if err := verifyModData(base + ".twld"); err != nil {
		return fmt.Errorf("verify world sidecar: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	target := filepath.Join(directory, o.Name)
	if err := copyNew(base+".twld", target+".twld"); err != nil {
		return err
	}
	if err := copyNew(base+".wld", target+".wld"); err != nil {
		os.Remove(target + ".twld")
		return err
	}
	return nil
}

func copyNew(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := io.Copy(out, in)
	if err := errors.Join(writeErr, out.Close()); err != nil {
		os.Remove(dst)
		return err
	}
	return nil
}

// -autocreate cannot select the world evil. Use the same menu as an operator
// and wait for the saved world to appear in the freshly reloaded world list.
func menu(o Options) []byte {
	text := fmt.Sprintf("n\n%d\n%d\n%d\n%s\n%s\n", sizes[o.Size].choice, difficulties[o.Difficulty], evils[o.Evil], o.Name, o.Seed)
	return ConsoleInput(text)
}

// ConsoleInput uses tModLoader's redirected stdin encoding on each platform.
func ConsoleInput(text string) []byte {
	if runtime.GOOS == "windows" { // tML Program.InitializeConsoleEncoding
		buf, _ := binary.Append(nil, binary.LittleEndian, utf16.Encode([]rune(text)))
		return buf
	}
	return []byte(text)
}

// tML prints the failure to the dedicated console and can leave the menu
// running. Do not copy exception details or file paths into the host error.
func generatorFailure(line string) error {
	switch {
	case strings.Contains(line, "A problem was encountered during world generation"):
		return errors.New("tModLoader reported a world generation error")
	case strings.Contains(line, "Fatal Error"), strings.Contains(line, "An error occurred while loading"):
		return errors.New("tModLoader failed to start world generation")
	}
	return nil
}

// A malformed telemetry record must not stop generation. Drain oversized
// records as a single line without interpreting a fragment as menu output.
func generatorLine(r *bufio.Reader) (string, error) {
	line, more, err := r.ReadLine()
	if !more {
		return string(line), err
	}
	if !bytes.HasPrefix(line, []byte("PYLON_")) {
		return "", bufio.ErrTooLong
	}
	for more {
		_, more, err = r.ReadLine()
	}
	return "", err
}

func generate(parent context.Context, h Host, temp string, o Options, size worldSize, report func(Progress)) error {
	ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
	defer cancel()
	modded := o.Size == "atlas"
	args := append([]string{}, h.Args...)
	args = append(args, "-server", "-nosteam", "-steamworkshopfolder", filepath.Join(temp, "Workshop"),
		"-tmlsavedirectory", temp, "-ip", "127.0.0.1", "-noupnp", "-language", "en-US")
	exe := h.Executable
	if modded && runtime.GOOS == "linux" {
		exe, args = sandbox(h, temp, args)
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir = h.Dir
	// Do not pass host service credentials or startup hooks to tML.
	cmd.Env = []string{"HOME=" + temp, "USERPROFILE=" + temp, "DOTNET_CLI_HOME=" + temp, "DOTNET_CLI_TELEMETRY_OPTOUT=1"}
	if modded {
		if report != nil {
			cmd.Env = append(cmd.Env, "PYLON_WORLDGEN_PROGRESS=1", "PYLON_WORLDGEN_PREVIEW=1")
		}
		// Keep the generator offline even if the runtime tries to initialize Pylon.
		cmd.Env = append(cmd.Env, "PYLON_SIDECAR_URL=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1",
			"HTTPS_PROXY=http://127.0.0.1:1", "TMP="+temp, "TEMP="+temp, "APPDATA="+temp, "LOCALAPPDATA="+temp)
	}
	for _, name := range []string{"PATH", "SystemRoot", "WINDIR", "DOTNET_ROOT", "LD_LIBRARY_PATH", "LANG", "LC_ALL"} {
		if v, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+v)
		}
	}
	cmd.Stdin = bytes.NewReader(menu(o))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start world generator: %w", err)
	}

	reader := bufio.NewReaderSize(stdout, bufio.MaxScanTokenSize)
	progress := Progress{Evil: o.Evil}
	listed := false
	var failure error
	for {
		line, err := generatorLine(reader)
		if err != nil {
			if err != io.EOF {
				failure = fmt.Errorf("read world generator output: %w", err)
			}
			break
		}
		if line == "1\t\t"+o.Name {
			listed = true
			break
		}
		if modded && strings.HasPrefix(line, "PYLON_") {
			if report != nil && (progress.telemetry(line) || progress.readPreview(line, temp, size)) {
				report(progress)
			}
			continue
		}
		if failure = generatorFailure(line); failure != nil {
			break
		}
		if report != nil && progress.sample(line) {
			if !modded {
				progress.locateVanillaPass()
			}
			report(progress)
		}
	}
	// No quit command exists in the world selector. Stop the blocked menu and
	// reap the process before touching any of its files.
	if ctx.Err() != nil {
		_ = cmd.Wait()
		return ctx.Err()
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if failure != nil {
		return failure
	}
	if !listed {
		return errors.New("tModLoader stopped before listing the generated world")
	}
	if report != nil {
		progress.finish("Checking world save…")
		report(progress)
	}
	return nil
}
