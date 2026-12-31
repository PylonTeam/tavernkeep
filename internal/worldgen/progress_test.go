package worldgen

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPassProgress(t *testing.T) {
	p := Progress{Evil: "random"}
	if !p.telemetry(`PYLON_PASSES ["Reset","Terrain","Terrain"]`) ||
		!slices.Equal(p.Passes, []string{"Reset", "Terrain", "Terrain"}) {
		t.Fatal(p)
	}
	data, err := json.Marshal(p)
	if err != nil || strings.Contains(string(data), "passNumber") || strings.Contains(string(data), "passesComplete") {
		t.Fatalf("premature pass status: %s (%v)", data, err)
	}
	if !p.telemetry("PYLON_PASS 1 0") || p.PassNumber != 1 || p.Message != "Reset" {
		t.Fatal(p)
	}
	if !p.sample("1.2% - Resetting - 90%") || !p.telemetry("PYLON_PASS 2 1.234") ||
		p.Message != "Terrain" || p.Current != 0 || p.Overall != 1.234 {
		t.Fatal(p)
	}
	if !p.sample("1,2% - Making hills - 12%") || p.Overall != 1.234 || p.Current != 12 ||
		p.Message != "Making hills" || p.PassNumber != 2 || p.Evil != "random" {
		t.Fatal(p)
	}
	if !p.telemetry("PYLON_PASS 3 6.7E+1") || p.PassNumber != 3 || p.Overall != 67 || p.Current != 0 {
		t.Fatal(p)
	}
	if !p.telemetry("PYLON_DONE") || !p.PassesComplete || p.Overall != 100 || p.Current != 100 ||
		p.sample("90% - Late sample - 90%") || p.Message != "Saving world…" {
		t.Fatal(p)
	}
	p.finish("Checking world save…")
	if !p.PassesComplete || p.PassNumber != 3 || len(p.Passes) != 3 {
		t.Fatal(p)
	}
}

func TestMalformedPassProgress(t *testing.T) {
	var p Progress
	for _, line := range []string{
		"PYLON_PASS 1 0", "PYLON_DONE", `INFO: PYLON_PASSES ["Reset"]`, "PYLON_PASSES null",
		"PYLON_PASSES []", `PYLON_PASSES [""]`, `PYLON_PASSES [" "]`, `PYLON_PASSES ["a\nb"]`,
		`PYLON_PASSES ["\u001b[0m"]`, `PYLON_PASSES ["Reset",42]`, `PYLON_PASSES ["Reset"] extra`,
		`PYLON_PASSES ["` + strings.Repeat("x", 129) + `"]`,
		"PYLON_PASSES [" + strings.Repeat(`"X",`, 512) + `"Y"]`,
		`PYLON_PASSES ["Reset"]` + strings.Repeat(" ", 32<<10),
	} {
		if p.telemetry(line) || len(p.Passes) > 0 {
			t.Fatalf("accepted malformed manifest: %.64q", line)
		}
	}
	if !p.telemetry(`PYLON_PASSES ["Reset","Terrain"]`) || !p.telemetry("PYLON_PASS 1 0") {
		t.Fatal(p)
	}
	for _, line := range []string{
		`PYLON_PASSES ["Replacement"]`, "PYLON_DONE extra", " PYLON_PASS 2 10", "PYLON_PASS 2 15%",
		"PYLON_PASS 2 4,25", "PYLON_PASS 2 4 25", "PYLON_PASS 2 -1", "PYLON_PASS 2 101",
		"PYLON_PASS 2 NaN", "PYLON_PASS 2 Inf", "PYLON_PASS 2 1e500", "PYLON_PASS 2 0x1p0",
		"PYLON_PASS 0 5", "PYLON_PASS 3 5", "PYLON_PASS 1 5",
	} {
		if p.telemetry(line) || p.PassNumber != 1 || p.Message != "Reset" || p.PassesComplete {
			t.Fatalf("accepted %q: %+v", line, p)
		}
	}
}

func TestProgressWithoutReporter(t *testing.T) {
	p := Progress{Evil: "crimson"}
	if !p.sample("12.0% - Digging - 27.4%") || p.Overall != 12 || p.Current != 27.4 || p.Message != "Digging" {
		t.Fatal(p)
	}
	p.finish("Checking world save…")
	data, err := json.Marshal(p)
	if err != nil || strings.Contains(string(data), "pass") || p.Evil != "crimson" || p.Overall != 100 || p.Current != 100 {
		t.Fatal(string(data), err)
	}
}

func TestOversizedTelemetry(t *testing.T) {
	r := bufio.NewReaderSize(strings.NewReader("PYLON_PASSES "+strings.Repeat("x", 200)+
		"PYLON_DONE\r\nPYLON_PASS 2 31.7\r\n"), 32)
	if line, err := generatorLine(r); err != nil || line != "" {
		t.Fatal(line, err)
	}
	if line, err := generatorLine(r); err != nil || line != "PYLON_PASS 2 31.7" {
		t.Fatal(line, err)
	}
}

func TestGenerationTelemetryOptIn(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("the modded generator requires a dedicated bubblewrap installation on Linux")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PYLON_WORLDGEN_PROGRESS", "inherited")
	t.Setenv("PYLON_WORLDGEN_PREVIEW", "inherited")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	host := Host{Executable: exe, Dir: t.TempDir(), Args: []string{"-test.run=^TestTelemetryProcess$", "--"}}
	options := sample
	options.Size = "atlas"
	if err := generate(ctx, host, host.Dir, options, sizes["medium"], nil); err != nil {
		t.Fatal(err)
	}
	host.Args = append(host.Args, "report")
	var got []Progress
	if err := generate(ctx, host, host.Dir, options, sizes["medium"], func(p Progress) { got = append(got, p) }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 6 || got[1].PassNumber != 1 || got[2].Current != 43 || !got[3].PassesComplete ||
		got[3].Preview != nil || got[4].Preview == nil || got[4].Preview != got[5].Preview ||
		got[5].Message != "Checking world save…" || !got[5].PassesComplete || len(got[5].Passes) != 1 {
		t.Fatal(got)
	}
}

func TestTelemetryProcess(t *testing.T) {
	if !slices.Contains(os.Args, "--") {
		return
	}
	if slices.Contains(os.Args, "report") {
		if os.Getenv("PYLON_WORLDGEN_PROGRESS") != "1" || os.Getenv("PYLON_WORLDGEN_PREVIEW") != "1" {
			t.Fatal("missing telemetry opt-in")
		}
		fmt.Println(`PYLON_PASSES ["Terrain"]`)
		fmt.Println("PYLON_PASS 1 0")
		fmt.Println("43% - Hills - 43%")
		fmt.Println("PYLON_DONE")
		if err := os.WriteFile("pylon-preview.bin", previewFrame(t, 1, 1600*450*2), 0600); err != nil {
			t.Fatal(err)
		}
		fmt.Println("PYLON_PREVIEW 1")
		fmt.Println("100.0% - Finalizing world - 0.0%")
	} else if os.Getenv("PYLON_WORLDGEN_PROGRESS") != "" || os.Getenv("PYLON_WORLDGEN_PREVIEW") != "" {
		t.Fatal("unexpected telemetry opt-in")
	}
	fmt.Println("1\t\t" + sample.Name)
}
