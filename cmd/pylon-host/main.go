// pylon-host serves the controller socket or runs one independent game unit.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"resin/tavernkeep/internal/gamehost"
)

func main() {
	config := flag.String("config", "/pylon/config/host.json", "operator-owned server definitions")
	socket := flag.String("socket", "/run/pylon-host/control.sock", "private Unix socket")
	game := flag.String("game", "", "run one configured game under systemd")
	prepare := flag.String("prepare-pack", "", "install a stopped server's assigned pack without starting the game")
	flag.Parse()
	if *prepare != "" && *game != "" {
		log.Fatal("choose either -game or -prepare-pack")
	}
	if os.Geteuid() == 0 {
		log.Fatal("run as an unprivileged service account")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *config, *socket, *game, *prepare); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, configPath, socket, game, prepare string) error {
	f, err := os.Open(configPath)
	if err != nil {
		return err
	}
	defer f.Close()
	var cfg gamehost.Config
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return fmt.Errorf("trailing data in host config")
	}
	if prepare != "" {
		return gamehost.PreparePack(cfg, prepare)
	}
	if game != "" {
		return gamehost.RunGame(ctx, cfg, game)
	}
	if dir := os.Getenv("PYLON_WORLD_ARCHIVE"); dir != "" {
		cfg.WorldArchive = dir
	}
	host, err := gamehost.New(cfg)
	if err != nil {
		return err
	}
	defer host.Close()
	host.LinkDefaults()
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(socket, 0660); err != nil {
		return err
	}

	srv := &http.Server{Handler: host, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 3 * time.Minute, WriteTimeout: 4 * time.Minute, IdleTimeout: 30 * time.Second}
	host.AutoStart()
	go func() { <-ctx.Done(); srv.Close() }()
	if err := srv.Serve(listener); err != http.ErrServerClosed {
		return err
	}
	return nil
}
