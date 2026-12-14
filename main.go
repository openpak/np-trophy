// Command np-trophy serves native PS3 trophies and a separate private storage API.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"openpak/np-common/coreclient"
	"openpak/np-common/events"
	"openpak/np-common/nphttp"
	"openpak/np-common/ticket"
	"openpak/np-trophy/native"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	if err := run(); err != nil {
		slog.Error("np-trophy stopped", "err", err)
		os.Exit(1)
	}
}
func run() error {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	key := os.Getenv("NP_TROPHY_KEY")
	achAddr, achKey := os.Getenv("NP_ACHIEVEMENTS_ADDR"), os.Getenv("NP_ACHIEVEMENTS_KEY")
	if achAddr == "" || len(achKey) < 32 || len(key) < 32 {
		log.Error("NP_ACHIEVEMENTS_ADDR, NP_ACHIEVEMENTS_KEY (>= 32 bytes) and NP_TROPHY_KEY (>= 32 bytes) must be set")
		return fmt.Errorf("NP_ACHIEVEMENTS_ADDR, NP_ACHIEVEMENTS_KEY (>= 32 bytes) and NP_TROPHY_KEY (>= 32 bytes) must be set")
	}
	addr := os.Getenv("NP_TROPHY_ADDR")
	if addr == "" {
		addr = ":8530"
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	store, achConn, err := DialAchievements(achAddr, achKey)
	if err != nil {
		log.Error("achievements", "err", err)
		return err
	}
	defer achConn.Close()
	if len(os.Getenv("NP_CORE_KEY")) < 32 {
		return fmt.Errorf("NP_CORE_KEY must be at least 32 bytes")
	}
	core, err := coreclient.Dial(nphttp.Env("NP_CORE_ADDR", "localhost:7000"), os.Getenv("NP_CORE_KEY"))
	if err != nil {
		return err
	}
	defer core.Close()
	signer, err := ticket.Load(os.Getenv("NP_TICKET_KEY"))
	if err != nil {
		return err
	}
	resourceKey, err := os.ReadFile(os.Getenv("NP_TROPHY_RESOURCE_KEY"))
	if err != nil {
		return err
	}
	if len(resourceKey) != 20 {
		return fmt.Errorf("NP_TROPHY_RESOURCE_KEY must contain 20 bytes")
	}
	standing := events.NewState()
	gate := events.Gate{Client: core, State: standing}
	consumer := &events.Consumer{Core: core, State: standing, Log: log}
	go consumer.Run(ctx, 5*time.Second)
	svc := &native.Service{Core: gate, Tickets: signer, TrophyResourceKey: resourceKey, Trophies: nativeStore{store}}
	mux := http.NewServeMux()
	svc.Register(mux)
	nphttp.Health(mux)
	front, err := nphttp.Front()
	if err != nil {
		return err
	}
	// Private API binds separately and is never added to the console mux.
	private := nphttp.Server(addr, Handler(store, key, log))
	private.ReadHeaderTimeout = 5 * time.Second
	private.ReadTimeout = 5 * time.Second
	private.WriteTimeout = 5 * time.Second
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer ln.Close()
	privateErr := make(chan error, 1)
	go func() { privateErr <- private.Serve(ln); stop() }()
	drained := make(chan error, 1)
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		e := private.Shutdown(shutdown)
		if e != nil {
			_ = private.Close()
			if errors.Is(e, context.DeadlineExceeded) {
				e = nil
			}
		}
		drained <- e
	}()
	err = nphttp.Run(ctx, mux, nphttp.Env("NP_HTTP_ADDR", ":8531"), os.Getenv("NP_TLS_ADDR"), front)
	stop()
	if e := <-drained; err == nil {
		err = e
	}
	e := <-privateErr
	if err == nil && !errors.Is(e, http.ErrServerClosed) {
		err = e
	}
	return err
}
