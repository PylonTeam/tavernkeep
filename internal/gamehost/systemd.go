package gamehost

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var validID = regexp.MustCompile("^[a-z][a-z0-9-]{0,62}$")

// The host never accepts unit names, arguments or executable paths from HTTP.
const properties = "LoadState,ActiveState,Result,InvocationID,ActiveEnterTimestampMonotonic,CPUUsageNSec,MemoryCurrent,NRestarts,MemoryMax,TasksMax,LimitNOFILE"

type unitCommand func(context.Context, string, string) (unitStatus, error)

type unitStatus struct {
	state, invocation, result string
	entered                   uint64
	cpu, memory, restarts     *uint64
	limits                    unitLimits
}

type unitLimits struct{ memory, tasks, files string }

func systemd(parent context.Context, id, action string) (unitStatus, error) {
	if !validID.MatchString(id) {
		return unitStatus{}, errors.New("invalid server ID")
	}
	args := []string{"--no-pager", "--no-ask-password"}
	timeout := 3 * time.Second
	switch action {
	case "show":
		args = append(args, "--property="+properties)
	case "start":
	case "stop":
		timeout = 190 * time.Second // wait for the game's save and exit
	default:
		return unitStatus{}, errors.New("invalid service operation")
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	args = append(args, action, "pylon-game@"+id+".service")
	cmd := exec.CommandContext(ctx, "/usr/bin/systemctl", args...)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}
	body, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			log.Printf("systemctl %s %s: %s", action, id, exit.Stderr)
		}
		return unitStatus{}, fmt.Errorf("systemctl %s %s: %w", action, id, err)
	}
	if action == "show" {
		return parseUnit(string(body))
	}
	return unitStatus{}, nil
}

func counter(value string) *uint64 {
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil || n == math.MaxUint64 {
		return nil
	}
	return &n
}

func parseUnit(text string) (unitStatus, error) {
	p := map[string]string{}
	for line := range strings.SplitSeq(text, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			p[k] = v
		}
	}
	if p["LoadState"] != "loaded" {
		return unitStatus{}, errors.New("game unit missing or masked")
	}
	u := unitStatus{invocation: p["InvocationID"], result: p["Result"], cpu: counter(p["CPUUsageNSec"]), memory: counter(p["MemoryCurrent"]), restarts: counter(p["NRestarts"])}
	u.limits = unitLimits{p["MemoryMax"], p["TasksMax"], p["LimitNOFILE"]}
	if v := counter(p["ActiveEnterTimestampMonotonic"]); v != nil {
		u.entered = *v
	}
	switch p["ActiveState"] {
	case "active", "reloading":
		u.state = "running"
	case "activating":
		u.state = "starting"
	case "deactivating":
		u.state = "stopping"
	case "inactive":
		u.state = "stopped"
	case "failed":
		u.state = "crashed"
	default:
		return unitStatus{}, errors.New("unknown systemd unit state")
	}
	return u, nil
}

// Usage belongs to the game unit's cgroup, including the console wrapper.
// Absent metrics stay absent. CPU is measured between reads, one core = 100%.
type Health struct {
	CPUPercent       *float64 `json:"cpuPercent,omitempty"`
	MemoryBytes      *uint64  `json:"memoryBytes,omitempty"`
	MemoryTotalBytes uint64   `json:"memoryTotalBytes,omitempty"`
	UptimeSeconds    *uint64  `json:"uptimeSeconds,omitempty"`
	Restarts         *uint64  `json:"restarts,omitempty"`
}

type cpuSample struct {
	at    time.Time
	nanos uint64
}

func (s *instance) health(u unitStatus, now time.Time, micros uint64) *Health {
	if u.state == "stopped" {
		return nil
	}
	h := &Health{Restarts: u.restarts}
	if u.state != "running" {
		return h
	}
	h.MemoryBytes = u.memory
	if u.memory != nil {
		h.MemoryTotalBytes = hostMemoryBytes()
	}
	if u.entered > 0 && micros >= u.entered {
		seconds := (micros - u.entered) / 1_000_000
		h.UptimeSeconds = &seconds
	}
	if u.cpu != nil {
		previous := s.sample
		elapsed := now.Sub(previous.at)
		if previous.at.IsZero() || elapsed >= time.Second {
			if !previous.at.IsZero() && elapsed <= 30*time.Second && *u.cpu >= previous.nanos {
				percent := math.Round(float64(*u.cpu-previous.nanos)*1000/float64(elapsed)) / 10
				s.cpu = &percent
			} else {
				s.cpu = nil
			}
			s.sample = cpuSample{now, *u.cpu}
		}
		h.CPUPercent = s.cpu
	}
	return h
}
