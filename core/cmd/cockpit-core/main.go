package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"gemini-cockpit/internal/account"
	"gemini-cockpit/internal/api"
	"gemini-cockpit/internal/config"
	"gemini-cockpit/internal/mcpserver"
	"gemini-cockpit/internal/netproxy"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		runMCPStdio()
		return
	}
	portFlag := flag.Int("port", 0, "override local API port")
	autoProxy := flag.Bool("auto-proxy", false, "start WinDivert per-app proxy immediately on launch")
	flag.Parse()

	store, err := config.LoadStore()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if *portFlag > 0 && *portFlag <= 65535 {
		_, _ = store.Update(func(c *config.Config) error {
			c.APIPort = *portFlag
			return nil
		})
	}
	cfg := store.Get()

	var srv *api.Server
	broadcast := func(event string, payload any) {
		if srv != nil {
			srv.Broadcast(event, payload)
		}
	}

	proxyEngine := netproxy.NewEngine(store, broadcast)
	accMgr := account.NewManager(store, broadcast, func(p config.ProxyConfig) {
		proxyEngine.SetUpstream(p)
	})
	proxyEngine.SetUpstream(accMgr.EffectiveProxy(cfg.ActiveAccountID))

	srv = api.NewServer(store, accMgr, proxyEngine)

	addr := fmt.Sprintf("127.0.0.1:%d", cfg.APIPort)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("listen %s: %v", addr, err)
	}
	httpSrv := &http.Server{Handler: srv.LocalHandler()}

	if err := config.WriteRuntime(config.RuntimeInfo{
		PID:     os.Getpid(),
		APIPort: cfg.APIPort,
		Token:   cfg.APIToken,
		DataDir: config.DataDir(),
		IsAdmin: netproxy.IsAdmin(),
	}); err != nil {
		log.Printf("warning: write runtime.json: %v", err)
	}
	defer config.RemoveRuntime()

	if err := srv.SyncLANListener(); err != nil {
		log.Printf("warning: LAN listener failed: %v", err)
	}

	if *autoProxy || cfg.ProxyAutoStart {
		if err := proxyEngine.Start(); err != nil {
			log.Printf("warning: auto-start proxy failed: %v", err)
		}
	}

	go func() {
		log.Printf("gemini-cockpit-core listening on http://%s (admin=%v)", addr, netproxy.IsAdmin())
		if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http serve: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	srv.SetShutdownFunc(func() {
		select {
		case sigCh <- syscall.SIGTERM:
		default:
		}
	})
	<-sigCh

	log.Printf("shutting down...")
	_ = proxyEngine.Stop()
	srv.StopLAN()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
}

func runMCPStdio() {
	store, err := config.LoadStore()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	proxyEngine := netproxy.NewEngine(store, nil)
	accMgr := account.NewManager(store, nil, func(p config.ProxyConfig) {
		proxyEngine.SetUpstream(p)
	})
	srv := api.NewServer(store, accMgr, proxyEngine)
	if err := mcpserver.ServeStdio(context.Background(), srv.MCPServer()); err != nil {
		log.Fatalf("mcp stdio: %v", err)
	}
}
