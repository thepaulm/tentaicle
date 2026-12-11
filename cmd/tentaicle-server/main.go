package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/thepaulm/tentaicle/internal/registry"
)

func main() {
	if err := command(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		log.Printf("ERROR: %v", err)
		os.Exit(1)
	}
}

func command(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: tentaicle-server serve|keygen|users|backup|probe-init|probe [flags]")
	}
	if args[0] == "--help" || args[0] == "-h" {
		fmt.Println("usage: tentaicle-server serve|keygen|users|backup|probe-init|probe [flags]\nserve: Google-authenticated registry behind an HTTPS proxy\nusers: add, list, or remove allowed Google accounts\nkeygen: create a private grant-signing key\nbackup: take a private daily SQLite backup\nprobe-init, probe: separate scoped-token test mode")
		return nil
	}
	switch args[0] {
	case "serve", "users", "keygen", "backup":
		return authenticatedCommand(args)
	case "probe-init":
		flags := flag.NewFlagSet("probe-init", flag.ContinueOnError)
		dir := flags.String("dir", "", "new private directory for test configuration and credentials")
		machine := flags.String("machine", "remote-test", "assigned remote machine name")
		hosts := flags.String("hosts", "localhost,127.0.0.1,::1", "comma-separated coordinator DNS names/IPs for its seven-day TLS certificate")
		ice := flags.String("ice-server", "", "optional STUN/TURN URL reachable by both peers")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *dir == "" {
			return errors.New("--dir is required")
		}
		return initialize(*dir, *machine, *hosts, *ice)
	case "probe":
		flags := flag.NewFlagSet("probe", flag.ContinueOnError)
		configPath := flags.String("config", "", "private registry JSON config file")
		listen := flags.String("listen", "127.0.0.1:43817", "HTTPS listen address")
		cert := flags.String("tls-cert", "", "server certificate PEM")
		key := flags.String("tls-key", "", "server private key PEM")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *configPath == "" || *cert == "" || *key == "" {
			return errors.New("--config, --tls-cert, and --tls-key are required")
		}
		data, err := registry.ReadPrivateFile(*configPath)
		if err != nil {
			return err
		}
		var config registry.Config
		if err := json.Unmarshal(data, &config); err != nil {
			return errors.New("invalid registry config JSON")
		}
		if err := registry.CheckICEConfig(config); err != nil {
			return err
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		handler, err := registry.New(ctx, config)
		if err != nil {
			return err
		}
		server := &http.Server{Addr: *listen, Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
			IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 * 1024, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13}}
		go func() {
			<-ctx.Done()
			shutdownCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
			defer done()
			server.Shutdown(shutdownCtx)
		}()
		log.Printf("test registry listening with TLS on %s", *listen)
		err = server.ListenAndServeTLS(*cert, *key)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	default:
		return errors.New("unknown command; use serve, users, keygen, backup, probe-init, or probe")
	}
}

func initialize(dir, machine, hosts, ice string) error {
	config := registry.Config{}
	tokens := make(map[string]string)
	for _, role := range []string{"client", "agent"} {
		value := make([]byte, 32)
		if _, err := rand.Read(value); err != nil {
			return err
		}
		token := base64.RawURLEncoding.EncodeToString(value)
		hash := sha256.Sum256([]byte(token))
		credential := registry.Credential{TokenHash: hex.EncodeToString(hash[:]), User: "test-user", Role: role}
		if role == "agent" {
			credential.Machine = machine
		}
		config.Credentials = append(config.Credentials, credential)
		tokens[role] = token
	}
	if ice != "" {
		server := registry.ICEServer{URLs: []string{ice}}
		if strings.HasPrefix(ice, "turn:") || strings.HasPrefix(ice, "turns:") {
			server.Username = os.Getenv("TENTAICLE_PROBE_TURN_USER")
			server.Credential = os.Getenv("TENTAICLE_PROBE_TURN_PASSWORD")
		}
		config.ICEServers = []registry.ICEServer{server}
	}
	if err := registry.CheckICEConfig(config); err != nil {
		return err
	}
	if _, err := registry.New(context.Background(), config); err != nil {
		return err
	}
	ca, cert, key, err := certificates(hosts)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	// Refuse to overwrite credentials, certificates, or an existing state directory.
	if err := os.Mkdir(dir, 0700); err != nil {
		return fmt.Errorf("create new test directory: %w", err)
	}
	files := map[string][]byte{"registry.json": data, "ca.crt": ca, "server.crt": cert, "server.key": key,
		"client.token": []byte(tokens["client"] + "\n"), "agent.token": []byte(tokens["agent"] + "\n")}
	for name, contents := range files {
		if err := os.WriteFile(filepath.Join(dir, name), contents, 0600); err != nil {
			return err
		}
	}
	fmt.Printf("Created private test configuration in %s\nRemote peer needs agent.token and ca.crt; local client needs client.token and ca.crt.\nClient tokens authorize access to the configured test machine. TLS certificates expire in seven days.\n", dir)
	return nil
}

func certificates(hosts string) ([]byte, []byte, []byte, error) {
	caPub, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	serial := func() *big.Int { value, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128)); return value }
	now := time.Now()
	caTemplate := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: "Tentaicle test CA"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(7 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, caPub, caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	serverPub, serverKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	server := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: "Tentaicle test registry"},
		NotBefore: caTemplate.NotBefore, NotAfter: caTemplate.NotAfter, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	for _, host := range strings.Split(hosts, ",") {
		host = strings.TrimSpace(host)
		if host == "" || strings.ContainsAny(host, "/\\ \t\r\n") {
			return nil, nil, nil, errors.New("invalid certificate host")
		}
		if ip := net.ParseIP(host); ip != nil {
			server.IPAddresses = append(server.IPAddresses, ip)
		} else {
			server.DNSNames = append(server.DNSNames, host)
		}
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, server, caTemplate, serverPub, caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(serverKey)
	if err != nil {
		return nil, nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), nil
}
