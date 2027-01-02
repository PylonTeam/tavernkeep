// Package gamehost routes admin operations to independent systemd game units.
package gamehost

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"resin/tavernkeep/internal/worldgen"
)

type Config struct {
	PackRoot     string         `json:"packRoot,omitempty"`
	WorldArchive string         `json:"worldArchive,omitempty"`
	Generator    *worldgen.Host `json:"generator,omitempty"`
	Servers      []Server       `json:"servers"`
}

type Server struct {
	ID              string        `json:"id"`
	Port            int           `json:"port"`
	WorldDir        string        `json:"worldDir"`
	InitialWorld    string        `json:"initialWorld,omitempty"` // optional filename on first use
	Launch          worldgen.Host `json:"launch"`
	AllowGeneration bool          `json:"allowGeneration"`
	AutoStart       bool          `json:"autoStart"`
}

type Request struct {
	Server  string `json:"server"`
	Port    int    `json:"port"`
	Action  string `json:"action"`
	Command string `json:"command,omitempty"` // never decoded from website edits
	Edit
}

type Edit struct {
	Revision string            `json:"revision,omitempty"`
	World    string            `json:"world,omitempty"`
	Options  *worldgen.Options `json:"options,omitempty"`
}

type Status struct {
	Atlas          *Dimensions        `json:"atlas,omitempty"`
	AdventureFloor int                `json:"adventureFloor,omitempty"`
	Health         *Health            `json:"health,omitempty"`
	Specs          []SpecGroup        `json:"specs,omitempty"`
	Revision       string             `json:"revision"`
	State          string             `json:"state"`
	Stage          string             `json:"stage,omitempty"`
	StagePercent   *int               `json:"stagePercent,omitempty"`
	StageDetail    string             `json:"stageDetail,omitempty"`
	Generation     *worldgen.Progress `json:"generation,omitempty"`
	Operation      *Operation         `json:"operation,omitempty"`
	Selected       string             `json:"selected"`
	Worlds         []World            `json:"worlds"`
	CanGenerate    bool               `json:"canGenerate"`
	Problem        string             `json:"problem,omitempty"`
	GenerationOnly bool               `json:"generationOnly,omitempty"`
}

type Host struct {
	releases           sync.Mutex
	adventureFloor     atomic.Int64
	archiveScanPending atomic.Bool
	unit               unitCommand
	config             Config
	servers            map[string]*instance
	ctx                context.Context
	cancel             context.CancelFunc
	generating         chan struct{}
	generate           func(context.Context, string, worldgen.Options, worldgen.Host, string, func(worldgen.Progress)) error
	jobs               sync.WaitGroup
}

type instance struct {
	packID, packDir                    string
	config                             Server
	host                               *Host
	mu                                 sync.Mutex
	state, selected, revision, problem string
	invocation                         string
	pending                            bool
	generation                         *worldgen.Progress
	operation                          *Operation
	sample                             cpuSample
	cpu                                *float64
	specs                              specCache
	limits                             unitLimits
}

func New(config Config) (*Host, error) {
	if config.PackRoot != "" && !filepath.IsAbs(config.PackRoot) {
		return nil, errors.New("packRoot must be absolute")
	}
	if config.WorldArchive != "" && !filepath.IsAbs(config.WorldArchive) {
		return nil, errors.New("worldArchive must be absolute")
	}
	if len(config.Servers) == 0 {
		return nil, errors.New("no game servers configured")
	}
	if g := config.Generator; g != nil && (!filepath.IsAbs(g.Executable) || !filepath.IsAbs(g.Dir)) {
		return nil, errors.New("world generator needs an absolute executable and working directory")
	}
	h := &Host{unit: systemd, config: config, servers: make(map[string]*instance), generating: make(chan struct{}, 1), generate: worldgen.GeneratePack}
	ports, folders := map[int]bool{}, map[string]bool{}
	for _, cfg := range config.Servers {
		s, err := configuredInstance(cfg)
		if err != nil {
			return nil, err
		}
		if config.PackRoot != "" {
			if err := checkManagedSave(s.config); err != nil {
				return nil, err
			}
		}
		if folders[s.config.WorldDir] || h.servers[cfg.ID] != nil || ports[cfg.Port] {
			return nil, fmt.Errorf("duplicate server, port or world directory for %q", cfg.ID)
		}
		if cfg.AllowGeneration && config.Generator == nil {
			return nil, fmt.Errorf("missing generator for %q", cfg.ID)
		}
		// Only the controller performs recovery. The game runner already
		// holds the world lock and must refuse an incomplete save.
		if _, err := os.Lstat(filepath.Join(s.config.WorldDir, removing)); err == nil {
			if err := recoverWorldFiles(s.config.WorldDir); err != nil {
				log.Printf("%s: recover interrupted world removal: %v", cfg.ID, err)
			}
		}
		s.host = h
		if ServerMode(cfg.ID) == "adventure" {
			list, _ := worlds(s.config.WorldDir)
			h.noteAdventureWorlds(list)
			if archived, err := s.archivedWorlds(); err == nil {
				h.noteAdventureWorlds(archived)
			} else {
				h.archiveScanPending.Store(true)
			}
		}
		h.servers[cfg.ID], folders[s.config.WorldDir], ports[cfg.Port] = s, true, true
	}
	h.ctx, h.cancel = context.WithCancel(context.Background())
	return h, nil
}

func configuredInstance(cfg Server) (*instance, error) {
	if !filepath.IsAbs(cfg.WorldDir) || !ValidServer(cfg.ID, cfg.Port) {
		return nil, fmt.Errorf("invalid server, port or world directory for %q", cfg.ID)
	}
	if !filepath.IsAbs(cfg.Launch.Executable) || !filepath.IsAbs(cfg.Launch.Dir) {
		return nil, fmt.Errorf("invalid launcher for %q", cfg.ID)
	}
	for _, arg := range cfg.Launch.Args {
		switch strings.ToLower(arg) {
		case "-world", "-worldname", "-autocreate", "-port", "-server":
			return nil, fmt.Errorf("host supplies server, world and port flags for %s", cfg.ID)
		}
	}
	// A missing mount on one instance must not take down the control socket.
	if dir, err := filepath.EvalSymlinks(cfg.WorldDir); err == nil {
		cfg.WorldDir = dir
	}
	s := &instance{config: cfg}
	s.transition("stopped", "")
	return s, nil
}

func (s *instance) transition(state, problem string) {
	s.state, s.problem, s.revision = state, problem, rand.Text()
	s.generation = nil
	s.sample, s.cpu = cpuSample{}, nil
}

func (s *instance) refresh() (*Health, error) {
	if s.pending {
		if s.state == "stopping" || s.state == "restarting" {
			s.observeStop(false)
		}
		s.limits = unitLimits{}
		return nil, nil
	}
	u, err := s.host.unit(s.host.ctx, s.config.ID, "show")
	if err != nil {
		log.Printf("%s: %v", s.config.ID, err)
		return nil, ErrUnavailable
	}
	// systemd can clear InvocationID after a crash. Retain the identity
	// just for the final read of this runner's stage timestamps.
	startupInvocation := u.invocation
	if startupInvocation == "" && IsStopped(u.state) {
		startupInvocation = s.invocation
	}
	if s.state != u.state || s.invocation != u.invocation {
		problem := ""
		if s.state == "starting" || s.state == "stopping" || s.state == "restarting" {
			problem = s.problem
		}
		if u.state == "crashed" && problem == "" {
			problem = "The game service failed. Check its journal before starting again."
		}
		s.transition(u.state, problem)
		s.invocation = u.invocation
	}
	s.observeStartup(startupInvocation)
	s.limits = u.limits
	return s.health(u, time.Now(), monotonicMicros()), nil
}

func (h *Host) server(id string, port int) *instance {
	s := h.servers[id]
	if s == nil || s.config.Port != port {
		return nil
	}
	return s
}

func (h *Host) Apply(r Request) (Status, error) {
	return h.applyContext(h.ctx, r)
}

func (h *Host) applyContext(ctx context.Context, r Request) (Status, error) {
	s := h.server(r.Server, r.Port)
	if s == nil {
		return Status{}, errors.New("This server is not configured on the Linux host.")
	}
	// The socket historically ignores unused edit fields except on host.info.
	if r.Action == ActionInfo && !r.ValidEdit() {
		return Status{}, errors.New("Host information is read-only.")
	}
	if r.Action != ActionConsole && r.Command != "" {
		return Status{}, errors.New("Unexpected console command.")
	}
	s.mu.Lock()
	result, err := h.applyLocked(ctx, s, r)
	limits := s.limits
	s.mu.Unlock()
	// Reading devices and filesystems must not hold up lifecycle operations.
	if r.Action == ActionInfo && err == nil {
		result.Specs = s.specs.get(s.config, h.config.PackRoot, limits)
	}
	return result, err
}

func (h *Host) applyLocked(ctx context.Context, s *instance, r Request) (Status, error) {
	if h.ctx.Err() != nil {
		return Status{}, errors.New("Host is shutting down.")
	}
	// A console caller can disconnect while another operation holds the slot.
	if err := ctx.Err(); err != nil {
		return Status{}, err
	}
	health, err := s.refresh()
	if err != nil {
		return Status{}, err
	}
	list, scanErr := worlds(s.config.WorldDir)
	// A save volume may return after startup, or with a different
	// selection. Invalidate confirmations based on the old snapshot.
	var selectionErr error
	if scanErr == nil && !s.pending {
		selectionErr = s.refreshSelection(list)
	}
	var atlas *Dimensions
	var packProblem error
	var floor int
	adventure := ServerMode(s.config.ID) == "adventure"
	if adventure {
		// If the backup volume was offline at startup, include every
		// slot's archived numbers once it returns, before naming a world.
		if h.archiveScanPending.Load() && r.Action == ActionRead {
			complete := true
			for _, slot := range h.servers {
				archived, err := slot.archivedWorlds()
				if err != nil {
					complete = false
					continue
				}
				h.noteAdventureWorlds(archived)
			}
			if complete {
				h.archiveScanPending.Store(false)
			}
		}
		floor = h.noteAdventureWorlds(list)
	}
	allowUnavailable := r.ReadOnly() || r.Action == ActionStop || r.Action == ActionConsole
	// A new assignment invalidates open confirmations, including world size.
	if !s.pending {
		id, dir, err := assignedPack(h.config.PackRoot, s.config.ID)
		packProblem = err
		if err != nil && !allowUnavailable {
			return Status{}, err
		}
		if err == nil && id != s.packID {
			s.packID, s.packDir, s.revision = id, dir, rand.Text()
		}
	}
	assignmentOK := packProblem == nil
	if adventure && s.packDir == "" && s.config.AllowGeneration && assignmentOK {
		packProblem = errors.New("Assign an Adventure package with AtlasGen before generating a world.")
	}
	if adventure && s.packDir != "" && assignmentOK {
		w, height, err := worldgen.AtlasGenerationSize(s.packDir)
		if err == nil {
			atlas = &Dimensions{w, height}
		} else {
			packProblem = err
		}
	}
	if packProblem != nil && r.Action == ActionGenerate {
		return Status{}, packProblem
	}
	if scanErr != nil {
		// An unavailable directory must never prevent access to the
		// supervisor's state or a request to stop an existing process.
		if !allowUnavailable {
			if errors.Is(scanErr, errInterruptedRemoval) {
				return Status{}, errInterruptedRemoval
			}
			return Status{}, errors.New("The world directory is unavailable.")
		}
		list = []World{}
	}
	if !r.ReadOnly() {
		if r.Revision != s.revision {
			return Status{}, errors.New("Server state changed. Refresh and try again.")
		}
		if err := s.apply(ctx, r, list); err != nil {
			return Status{}, err
		}
		if r.Action == ActionDelete {
			list = slices.DeleteFunc(list, func(w World) bool { return w.ID == r.World })
		}
		health = nil
	}
	result := Status{Health: health, Revision: s.revision, State: s.state, Selected: s.selected, Worlds: list, CanGenerate: s.config.AllowGeneration, Problem: s.problem}
	result.Atlas, result.AdventureFloor = atlas, floor
	startup := s.startup()
	result.Stage, result.StagePercent, result.StageDetail = startup.stage, startup.percent, startup.detail
	result.Generation = s.generation
	result.Operation = s.operation.snapshot()
	if selectionErr != nil && result.Problem == "" && r.Action != ActionSelect {
		result.Problem = selectionErr.Error()
	}
	if scanErr != nil {
		result.CanGenerate = false
		result.Problem = "The world directory is unavailable."
		if errors.Is(scanErr, errInterruptedRemoval) {
			result.Problem = errInterruptedRemoval.Error()
		}
	} else if packProblem != nil {
		result.CanGenerate = false
		// Generation settings do not prevent hosting an existing world. Never
		// replace a real lifecycle failure with the generation warning.
		if result.Problem == "" {
			result.Problem = packProblem.Error()
			result.GenerationOnly = assignmentOK
		}
	}
	return result, nil
}

func (s *instance) apply(ctx context.Context, r Request, list []World) error {
	switch r.Action {
	case ActionConsole:
		if r.World != "" || r.Options != nil {
			return errors.New("Unexpected world settings for a console command.")
		}
		return s.sendConsole(ctx, r.Command)
	case ActionStop, ActionRestart:
		restart := r.Action == ActionRestart
		if !CanStop(s.state, restart) {
			return errors.New("The server is not running.")
		}
		s.requestStop(restart)
		return nil
	case ActionStart, ActionSelect, ActionDelete, ActionGenerate:
		if s.pending || !IsStopped(s.state) {
			return errors.New("Wait until the server has stopped.")
		}
	default:
		return errors.New("Unknown host action.")
	}
	if !s.portFree() {
		return errors.New("The game port is already in use outside this host.")
	}
	if r.Action == ActionStart {
		return s.start(list)
	}
	release, err := lockWorld(s.config.WorldDir)
	if err != nil {
		return errors.New("The world is in use. Refresh and try again.")
	}
	if r.Action == ActionSelect {
		defer release()
		for _, w := range list {
			if r.World == w.ID {
				if err := s.selectWorld(w); err != nil {
					return errors.New("Could not save the selected world.")
				}
				s.transition(s.state, "")
				return nil
			}
		}
		return errors.New("That world is no longer available.")
	}
	if r.Action == ActionDelete {
		defer release()
		// The initial scan preceded the lock. Check the same on-disk
		// selection that a newly launched game would use.
		current, err := worlds(s.config.WorldDir)
		if err != nil {
			return errors.New("The world directory is unavailable.")
		}
		if err := s.refreshSelection(current); err != nil {
			return err
		}
		if r.Revision != s.revision {
			return errors.New("Server state changed. Refresh and try again.")
		}
		if r.World == s.selected {
			return errors.New("Select another world before deleting this one.")
		}
		for _, w := range current {
			if r.World == w.ID {
				if err := deleteWorld(w); err != nil {
					log.Printf("%s: delete world %q: %v", s.config.ID, w.Name, err)
					return errors.New("Could not delete the world.")
				}
				log.Printf("%s: deleted world %q", s.config.ID, w.Name)
				s.revision = rand.Text()
				return nil
			}
		}
		return errors.New("That world is no longer available.")
	}
	if !s.config.AllowGeneration || r.Options == nil {
		release()
		return errors.New("World generation is not configured for this server.")
	}
	if err := ValidateGeneration(*r.Options, ServerMode(s.config.ID) == "adventure"); err != nil {
		release()
		return err
	}
	if HasWorldName(list, r.Options.Name) {
		release()
		return errors.New("A world with this name already exists. Choose another name.")
	}
	if err := s.checkArchive(r.Options.Name); err != nil {
		release()
		return err
	}
	select {
	case s.host.generating <- struct{}{}:
		// Check shared match numbers after taking the global generation
		// slot so a previous job cannot publish one between check and use.
		if err := s.checkAdventureNumber(r.Options.Name); err != nil {
			<-s.host.generating
			release()
			return err
		}
		s.pending = true
		s.transition("generating", "")
		s.operation = newOperation("generate", nowMS())
		s.generation = &worldgen.Progress{Evil: r.Options.Evil}
		s.host.jobs.Add(1)
		go s.runGeneration(*r.Options, release)
		return nil
	default:
		release()
		return errors.New("Another world is being generated. Try again when it finishes.")
	}
}

func (s *instance) portFree() bool {
	l, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(s.config.Port))
	if err != nil {
		return false
	}
	l.Close()
	return true
}

func (s *instance) start(list []World) error {
	if err := s.refreshSelection(list); err != nil {
		return err
	}
	for _, w := range list {
		if w.ID != s.selected {
			continue
		}
		if !s.operation.running() || s.operation.Kind != "restart" {
			s.operation = newOperation("start", nowMS())
		}
		s.operation.log(nowMS(), "systemctl start")
		if _, err := s.host.unit(s.host.ctx, s.config.ID, "start"); err != nil {
			at := nowMS()
			s.operation.log(at, "Could not start the game service")
			s.operation.finish("failed", at)
			log.Printf("%s: %v", s.config.ID, err)
			s.problem = "Could not start the game service. Check its journal and start limit."
			return errors.New(s.problem)
		}
		s.invocation = ""
		s.transition("starting", "")
		s.remember("running")
		return nil
	}
	return errors.New("Select an available world before starting.")
}

const desiredState = ".pylon-desired"

func (s *instance) remember(state string) {
	if err := s.store(desiredState, state); err != nil {
		log.Printf("%s: persist requested state: %v", s.config.ID, err)
		s.problem = "Could not save this startup preference. Check the world directory."
	}
}

// Keep stop asynchronous. systemctl stop waits for the wrapper to finish saving.
// A requested restart only starts a replacement after a clean stop.
func (s *instance) requestStop(restart bool) {
	s.beginStop(restart)
	s.pending = true
	if restart {
		s.transition("restarting", "")
	} else {
		s.transition("stopping", "")
	}
	// Never resume a half-finished restart after a controller or machine failure.
	s.remember("stopped")
	s.host.jobs.Add(1)
	go func() {
		defer s.host.jobs.Done()
		_, err := s.host.unit(s.host.ctx, s.config.ID, "stop")
		var u unitStatus
		if err == nil {
			s.mu.Lock()
			s.observeStop(true)
			s.mu.Unlock()
			u, err = s.host.unit(s.host.ctx, s.config.ID, "show")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if err != nil {
			s.observeStop(false)
		}
		s.pending = false
		if err != nil || u.state != "stopped" || u.result != "success" {
			s.operation.finish("failed", nowMS())
			if err != nil {
				log.Printf("%s: could not confirm game stop: %v", s.config.ID, err)
			} else {
				log.Printf("%s: stop returned state=%s result=%s", s.config.ID, u.state, u.result)
			}
			// Let the next read report the actual state. A denied stop, for
			// example, may leave the game running.
			s.problem = "A clean shutdown could not be confirmed. Check the game journal."
			return
		}
		s.invocation = u.invocation
		s.transition("stopped", s.problem)
		if !restart {
			s.operation.finish("complete", nowMS())
			return
		}
		if s.host.ctx.Err() != nil {
			s.operation.finish("cancelled", nowMS())
			return
		}
		s.operation.advance("service", nowMS())
		list, err := worlds(s.config.WorldDir)
		if err != nil || !s.portFree() {
			at := nowMS()
			s.operation.log(at, "World directory or game port unavailable")
			s.operation.finish("failed", at)
			s.problem = "Restart blocked. Check the world directory and game port."
		} else if err := s.start(list); err != nil {
			s.operation.finish("failed", nowMS())
			s.problem = err.Error()
		}
	}()
}

func (h *Host) AutoStart() {
	for _, s := range h.servers {
		wanted, err := os.ReadFile(filepath.Join(s.config.WorldDir, desiredState))
		if err != nil && !os.IsNotExist(err) {
			log.Printf("%s: read startup preference: %v", s.config.ID, err)
			continue
		}
		start := s.config.AutoStart
		if err == nil {
			start = strings.TrimSpace(string(wanted)) == "running"
		}
		if !start {
			continue
		}
		s.mu.Lock()
		if _, err := s.refresh(); err == nil && s.state == "stopped" {
			list, err := worlds(s.config.WorldDir)
			if err != nil || !s.portFree() {
				s.problem = "Automatic start blocked. Check the world directory and game port."
			} else if err := s.start(list); err != nil {
				s.problem = err.Error()
			}
		}
		s.mu.Unlock()
	}
}

// A controller upgrade must leave independently supervised games untouched.
func (h *Host) Close() {
	h.cancel()
	// Let in-flight Apply calls finish registering any asynchronous jobs.
	for _, s := range h.servers {
		s.mu.Lock()
		s.mu.Unlock()
	}
	h.jobs.Wait()
}
