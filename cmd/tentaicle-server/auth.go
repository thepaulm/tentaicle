package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/thepaulm/tentaicle/internal/auth"
	"github.com/thepaulm/tentaicle/internal/registry"
)

func authenticatedCommand(args []string) error {
	command := args[0]
	args = args[1:]
	if command == "keygen" {
		flags := flag.NewFlagSet("keygen", flag.ContinueOnError)
		out := flags.String("out", "", "new private grant-signing key file")
		if err := flags.Parse(args); err != nil {
			return err
		}
		if *out == "" || flags.NArg() != 0 {
			return errors.New("usage: tentaicle-server keygen --out <new-private-file>")
		}
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(*out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = f.Write(auth.EncodeSeed(key))
		closeErr := f.Close()
		if err != nil {
			return err
		}
		return closeErr
	}
	subcommand := ""
	if command == "users" {
		if len(args) == 0 {
			return errors.New("usage: tentaicle-server users add|list|remove|grant-admin --state-dir <directory> [user]")
		}
		subcommand = args[0]
		args = args[1:]
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	dir := flags.String("state-dir", "", "private persistent coordinator state directory")
	configFile := flags.String("config", "", "private Google-authenticated registry configuration")
	listen := flags.String("listen", "127.0.0.1:43816", "loopback HTTP listener behind a trusted HTTPS proxy")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *dir == "" || !filepath.IsAbs(*dir) {
		return errors.New("--state-dir must be an absolute private directory")
	}
	store, err := auth.OpenStore(filepath.Join(*dir, "registry.sqlite"))
	if err != nil {
		return err
	}
	defer store.Close()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if command == "users" {
		switch subcommand {
		case "add":
			if flags.NArg() != 1 {
				return errors.New("users add requires an email address after flags")
			}
			return store.AddUser(ctx, flags.Arg(0))
		case "grant-admin":
			if flags.NArg() != 1 {
				return errors.New("users grant-admin requires an email address after flags")
			}
			return store.GrantAdmin(ctx, flags.Arg(0))
		case "remove":
			if flags.NArg() != 1 {
				return errors.New("users remove requires a user ID or email after flags")
			}
			return store.RemoveUser(ctx, flags.Arg(0))
		case "list":
			if flags.NArg() != 0 {
				return errors.New("unexpected arguments")
			}
			users, err := store.Users(ctx)
			if err != nil {
				return err
			}
			fmt.Println("ID\tEMAIL\tENABLED\tGOOGLE_BOUND\tADMIN")
			for _, u := range users {
				fmt.Printf("%s\t%s\t%t\t%t\t%t\n", u.ID, u.Email, u.Enabled, u.Subject != "", u.Admin)
			}
			return nil
		default:
			return errors.New("unknown users command")
		}
	}
	if command == "backup" {
		if flags.NArg() != 0 {
			return errors.New("backup only requires --state-dir")
		}
		return store.DailyBackup(ctx, filepath.Join(*dir, "backups"), time.Now())
	}
	if flags.NArg() != 0 || *configFile == "" {
		return errors.New("serve requires --config and --state-dir")
	}
	host, _, err := net.SplitHostPort(*listen)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("serve requires a loopback IP listener; terminate public HTTPS in Nginx")
	}
	reload := make(chan os.Signal, 1)
	signal.Notify(reload, syscall.SIGHUP)
	defer signal.Stop(reload)
	cfg, err := readAuthConfig(*configFile)
	if err != nil {
		return err
	}
	service, err := auth.NewService(ctx, cfg, store)
	if err != nil {
		return err
	}
	ice, err := cfg.ICEConfig()
	if err != nil {
		return err
	}
	coordinator, err := registry.NewAuthenticatedWithICE(ctx, ice, service)
	if err != nil {
		return err
	}
	go func() {
		statsTicker := time.NewTicker(time.Minute)
		defer statsTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-statsTicker.C:
				stats := coordinator.Stats()
				slog.Info("registry counters", "online_agents", stats.OnlineAgents, "connection_attempts", stats.Attempts,
					"relay_selections", stats.Relayed, "disconnects", stats.Ended, "authorization_failures", stats.Denied)
			case <-reload:
				updated, err := readAuthConfig(*configFile)
				if err == nil {
					keys, keyErr := auth.LoadSigningKeys(updated)
					ice, iceErr := updated.ICEConfig()
					switch {
					case keyErr != nil:
						err = keyErr
					case iceErr != nil:
						err = iceErr
					default:
						if err = coordinator.SetICE(ice); err == nil {
							service.SetSigningKeys(keys)
						}
					}
				}
				if err != nil {
					log.Printf("registry configuration reload failed: %v", err)
					continue
				}
				log.Print("Reloaded ICE configuration and signing keys")
			}
		}
	}()
	service.OnRevoke = coordinator.Revalidate
	mux := http.NewServeMux()
	mux.Handle("/v1/auth/", service)
	mux.Handle("/", coordinator)
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		ready, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if store.Ready(ready) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	maintenanceDone := make(chan struct{})
	defer func() { cancel(); <-maintenanceDone }()
	go func() {
		defer close(maintenanceDone)
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for ctx.Err() == nil {
			backupCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			err := store.DailyBackup(backupCtx, filepath.Join(*dir, "backups"), time.Now())
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Printf("daily SQLite backup failed: %v", err)
			}
			select {
			case <-ctx.Done():
			case <-ticker.C:
			}
		}
	}()
	server := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 * 1024, ErrorLog: log.New(io.Discard, "", 0)}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		server.Shutdown(shutdown)
	}()
	log.Printf("Google-authenticated registry listening on loopback %s", *listen)
	err = server.ListenAndServe()
	cancel()
	<-shutdownDone
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func readAuthConfig(path string) (auth.Config, error) {
	var cfg auth.Config
	data, err := registry.ReadPrivateFile(path)
	if err != nil {
		return cfg, err
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&cfg) != nil {
		return cfg, errors.New("invalid authenticated registry configuration")
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return cfg, errors.New("invalid authenticated registry configuration")
	}
	return cfg, nil
}
