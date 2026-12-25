// Command vitals is a real-time, per-second infrastructure monitoring agent
// with a built-in dashboard, alerting, anomaly detection and streaming.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"vitals/internal/ai"
	"vitals/internal/auth"
	"vitals/internal/collectors"
	"vitals/internal/config"
	"vitals/internal/engine"
	"vitals/internal/export"
	"vitals/internal/functions"
	"vitals/internal/health"
	"vitals/internal/ml"
	"vitals/internal/notify"
	"vitals/internal/plugind"
	"vitals/internal/state"
	"vitals/internal/storage"
	"vitals/internal/stream"
	"vitals/internal/sysinfo"
	"vitals/internal/web"
	"vitals/internal/webpush"
)

func main() {
	log.SetFlags(log.LstdFlags)
	cfgPath := flag.String("config", "", "path to vitals.yaml (default: /etc/vitals/vitals.yaml if it exists)")
	dataDir := flag.String("data-dir", "", "override data directory")
	listen := flag.String("listen", "", "override listen address (e.g. :19990)")
	version := flag.Bool("version", false, "print version and exit")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: vitals [flags] [command]\n\nCommands:\n  run                      start the agent (default)\n  reset-password <user>    set a dashboard user's password (reads it from stdin)\n  mcp [-url URL]           bridge MCP over stdio to an agent (for MCP clients without HTTP support)\n\nFlags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *version {
		fmt.Println("vitals", sysinfo.Version)
		return
	}
	if flag.Arg(0) == "mcp" {
		mcpBridge(flag.Args()[1:])
		return
	}
	if *cfgPath == "" {
		if _, err := os.Stat("/etc/vitals/vitals.yaml"); err == nil {
			*cfgPath = "/etc/vitals/vitals.yaml"
		}
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if *dataDir != "" {
		cfg.DataDir = *dataDir
	}
	if *listen != "" {
		cfg.Web.Listen = *listen
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		log.Fatalf("data dir: %v", err)
	}
	switch flag.Arg(0) {
	case "", "run":
		run(cfg, *cfgPath)
	case "reset-password":
		resetPassword(cfg, flag.Arg(1))
	default:
		flag.Usage()
		os.Exit(2)
	}
}

func resetPassword(cfg *config.Config, user string) {
	if user == "" {
		log.Fatal("usage: vitals reset-password <user>")
	}
	st, err := state.Open(filepath.Join(cfg.DataDir, "state"))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Fprint(os.Stderr, "New password: ")
	pw, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	pw = strings.TrimSpace(pw)
	if len(pw) < 8 {
		log.Fatal("password must be at least 8 characters")
	}
	a := auth.New(st, true, false)
	if _, ok := st.User(user); !ok {
		h, s := auth.HashPassword(pw)
		if err := st.PutUser(state.User{Username: user, Role: "admin", Hash: h, Salt: s}); err != nil {
			log.Fatal(err)
		}
		fmt.Println("created admin user", user)
		return
	}
	if err := a.SetPassword(user, pw); err != nil {
		log.Fatal(err)
	}
	fmt.Println("password updated (restart the agent to drop existing sessions)")
}

func run(cfg *config.Config, cfgPath string) {
	if cfg.Collectors.ProcRoot != "" {
		collectors.ProcRoot = cfg.Collectors.ProcRoot
	}
	if cfg.Collectors.SysRoot != "" {
		collectors.SysRoot = cfg.Collectors.SysRoot
	}
	if cfgPath != "" {
		log.Printf("vitals %s starting (config %s, data %s)", sysinfo.Version, cfgPath, cfg.DataDir)
	} else {
		log.Printf("vitals %s starting (built-in defaults, data %s)", sysinfo.Version, cfg.DataDir)
	}
	info := sysinfo.Detect(collectors.ProcRoot, cfg.Hostname, cfg.DataDir, cfg.Labels)
	info.MLEnabled = cfg.ML.Enabled
	info.URL = cfg.Web.PublicURL

	mb := int64(1 << 20)
	store, err := storage.Open(filepath.Join(cfg.DataDir, "db"), []storage.TierConfig{
		{PagePoints: 1024, MaxBytes: cfg.Storage.Tier0MB * mb},
		{Every: cfg.Storage.Tier1Every, PagePoints: 256, MaxBytes: cfg.Storage.Tier1MB * mb},
		{Every: cfg.Storage.Tier2Every, PagePoints: 256, MaxBytes: cfg.Storage.Tier2MB * mb},
	})
	if err != nil {
		log.Fatalf("storage: %v", err)
	}
	mle := ml.New(cfg.ML, store)
	eng := engine.New(store, mle, filepath.Join(cfg.DataDir, "meta"))
	local := eng.SetLocal(info)

	st, err := state.Open(filepath.Join(cfg.DataDir, "state"))
	if err != nil {
		log.Fatalf("state: %v", err)
	}
	au := auth.New(st, config.On(cfg.Auth.Enabled, true), config.On(cfg.Auth.AnonymousRead, true))
	if au.Enabled {
		gen, err := au.EnsureAdmin(cfg.Auth.AdminPassword)
		if err != nil {
			log.Fatalf("auth: %v", err)
		}
		if gen != "" {
			pf := filepath.Join(cfg.DataDir, "initial-admin-password")
			os.WriteFile(pf, []byte(gen+"\n"), 0o600)
			log.Printf("created dashboard user 'admin' with password %q (also saved in %s)", gen, pf)
		}
	}

	var srv *web.Server
	disp := notify.New(func() []notify.Channel { return srv.AllChannels() }, cfg.Web.PublicURL)
	pusher := newPusher(cfg, st, au, disp)
	hl := health.New(eng, filepath.Join(cfg.DataDir, "health"), notify.Notifiers{disp, pusher}, st.Silences)
	ndReported := false
	reloadAlerts := func() {
		var defs, ndDefs []*health.Def
		if mode := strings.ToLower(cfg.Health.NetdataAlerts); mode != "no" && mode != "false" && mode != "off" {
			nh := health.NetdataHealth{StockDir: cfg.Health.NetdataStockDir, UserDir: cfg.Health.NetdataUserDir}
			if nh.StockDir == "" && nh.UserDir == "" {
				if user, stock := plugind.NetdataConfigDirs(&cfg.Plugins, cfg.Collectors.PluginDirs); stock != "" {
					nh = health.NetdataHealth{StockDir: filepath.Join(stock, "health.d"), UserDir: filepath.Join(user, "health.d"), Conf: filepath.Join(user, "netdata.conf")}
				}
			}
			if nh.StockDir != "" || nh.UserDir != "" {
				var errs []error
				ndDefs, errs = nh.Load()
				if !ndReported {
					log.Printf("health: %d Netdata alert definitions from %s %s", len(ndDefs), nh.StockDir, nh.UserDir)
					for _, err := range errs {
						log.Printf("health: %v", err)
					}
					ndReported = true
				}
			} else if mode == "yes" || mode == "true" || mode == "on" {
				log.Printf("health: netdata_alerts is on but no Netdata installation was found; set netdata_stock_dir")
			}
		}
		if config.On(cfg.Health.StockAlerts, true) {
			// Netdata's alerts replace Vitals' own for the charts they cover
			defs = append(defs, health.WithoutCovered(health.StockDefs(), ndDefs)...)
		}
		defs = append(defs, ndDefs...)
		fileDefs, err := config.LoadAlertDirs(cfg.Health.Dirs)
		if err != nil {
			log.Printf("health: %v", err)
		}
		defs = append(defs, fileDefs...)
		defs = append(defs, cfg.Health.Alerts...)
		defs = append(defs, st.Alerts()...)
		hl.SetDefs(defs)
	}
	reloadAlerts()

	hostPrefix := ""
	if pr := filepath.Clean(collectors.ProcRoot); pr != "/proc" && strings.HasSuffix(pr, "/proc") {
		hostPrefix = filepath.Dir(pr)
	}
	_, port, _ := strings.Cut(cfg.Web.Listen, ":")
	plugins := plugind.New(eng, local, plugind.Options{Config: cfg.Plugins, ExtraDirs: cfg.Collectors.PluginDirs, DataDir: cfg.DataDir,
		HostPrefix: hostPrefix, Hostname: info.Hostname, ListenPort: port, Version: sysinfo.Version,
		DisableApps: config.On(cfg.Collectors.Apps, true)})

	router := stream.NewRouter(local.GUID, web.LocalFunctions(plugins, local.GUID()))
	router.IsLocal = func(guid string) bool {
		h := eng.Host(guid)
		return h != nil && h.Virtual() != ""
	}
	receiver := stream.NewReceiver(eng, cfg.Stream.AcceptAPIKeys, router)
	var sender *stream.Sender
	if cfg.Stream.Destination != "" {
		if cfg.Stream.APIKey == "" {
			log.Fatal("stream: api_key is required when destination is set")
		}
		sender = stream.NewSender(eng, cfg.Stream.Config, router)
		sender.Upstream = receiver.OwnerOf
	}

	ctx, cancel := context.WithCancel(context.Background())
	stop := make(chan struct{})
	runner := collectors.NewRunner(local)
	c := cfg.Collectors
	if config.On(c.Proc, true) {
		runner.Start(ctx, collectors.NewProc(), time.Second)
	}
	if config.On(c.Apps, true) {
		runner.Start(ctx, collectors.NewApps(c.AppsGroups), time.Second)
	}
	if config.On(c.Cgroups, true) {
		runner.Start(ctx, collectors.NewCgroups(), time.Second)
	}
	if config.On(c.Sensors, true) {
		runner.Start(ctx, collectors.NewSensors(), time.Second)
	}
	runner.Start(ctx, collectors.NewAnomaly(eng), time.Second)
	functions.LogFiles = cfg.Logs.Files
	functions.HostRoot = hostPrefix // in a container, the host's logs are mounted under /host
	if cfg.Logs.MaxScan > 0 {
		functions.MaxLogScan = cfg.Logs.MaxScan
	}
	self := collectors.NewSelf(eng, runner)
	runner.Start(ctx, self, 5*time.Second)
	if config.On(c.IdleJitter, true) {
		runner.Start(ctx, collectors.NewIdleJitter(), time.Second)
	}
	if config.On(c.TC, true) {
		runner.StartAuto(ctx, collectors.NewTC(), time.Second)
	}
	var statsd *collectors.Statsd
	if config.On(cfg.Statsd.Enabled, true) {
		sc := cfg.Statsd
		if user, stock := plugind.NetdataConfigDirs(&cfg.Plugins, cfg.Collectors.PluginDirs); stock != "" {
			// Netdata's synthetic chart files first, so Vitals' own can replace them
			sc.ConfDirs = append([]string{filepath.Join(stock, "statsd.d"), filepath.Join(user, "statsd.d")}, sc.ConfDirs...)
		}
		statsd = collectors.NewStatsd(sc)
		runner.Start(ctx, statsd, time.Second)
	}
	for _, j := range c.Prometheus {
		runner.Start(ctx, collectors.NewPrometheus(j), time.Second)
	}
	type mk func(collectors.ServiceJob) collectors.Collector
	services := []struct {
		jobs []collectors.ServiceJob
		new  mk
		auto []collectors.ServiceJob
	}{
		{c.Nginx, func(j collectors.ServiceJob) collectors.Collector { return collectors.NewNginx(j) },
			[]collectors.ServiceJob{{Name: "local", URL: "http://127.0.0.1/stub_status"}, {Name: "local_basic", URL: "http://127.0.0.1/basic_status"}, {Name: "local_status", URL: "http://127.0.0.1/nginx_status"}}},
		{c.Apache, func(j collectors.ServiceJob) collectors.Collector { return collectors.NewApache(j) },
			[]collectors.ServiceJob{{Name: "local", URL: "http://127.0.0.1/server-status?auto"}}},
		{c.Redis, func(j collectors.ServiceJob) collectors.Collector { return collectors.NewRedis(j) },
			[]collectors.ServiceJob{{Name: "local", Address: "127.0.0.1:6379"}}},
		{c.Memcached, func(j collectors.ServiceJob) collectors.Collector { return collectors.NewMemcached(j) },
			[]collectors.ServiceJob{{Name: "local", Address: "127.0.0.1:11211"}}},
		{c.HTTPCheck, func(j collectors.ServiceJob) collectors.Collector { return collectors.NewHTTPCheck(j) }, nil},
		{c.PortCheck, func(j collectors.ServiceJob) collectors.Collector { return collectors.NewPortCheck(j) }, nil},
		{c.X509Check, func(j collectors.ServiceJob) collectors.Collector { return collectors.NewX509Check(j) }, nil},
		{c.DNSQuery, func(j collectors.ServiceJob) collectors.Collector { return collectors.NewDNSQuery(j) }, nil},
	}
	for _, sv := range services {
		for _, j := range sv.jobs {
			runner.Start(ctx, sv.new(j), time.Second)
		}
		if len(sv.jobs) == 0 && config.On(c.Autodetect, true) {
			for _, j := range sv.auto {
				runner.StartAuto(ctx, sv.new(j), time.Second)
			}
		}
	}
	plugins.Start(ctx)

	go mle.Run(stop)
	if config.On(cfg.Health.Enabled, true) {
		go hl.Run(stop)
	}
	go eng.RunMetaSaver(stop)
	var exporters []*export.Exporter
	for _, x := range cfg.Exporting {
		ex := export.New(eng, x)
		exporters = append(exporters, ex)
		go ex.Run(ctx)
	}
	self.Src = collectors.SelfSources{
		StoreErrs: store.Errors,
		Web:       web.WebState,
		Plugins: func() []collectors.PluginState {
			var out []collectors.PluginState
			for _, p := range plugins.Status() {
				if p.Enabled {
					out = append(out, collectors.PluginState{Name: p.Name, Running: p.State == "running", PID: p.PID})
				}
			}
			return out
		},
		Exporters: func() []collectors.ExportState {
			var out []collectors.ExportState
			for _, x := range exporters {
				st := x.Stats()
				out = append(out, collectors.ExportState{Name: st.Name, Cycle: st.Cycle, Buffered: float64(st.Buffered), Sent: float64(st.Sent), Lost: float64(st.Lost)})
			}
			return out
		},
	}
	if sender != nil {
		go sender.Run(ctx)
		log.Printf("stream: sending to %s", cfg.Stream.Destination)
	}
	if receiver.Enabled() {
		log.Printf("stream: accepting children (%d api key(s))", len(cfg.Stream.AcceptAPIKeys))
	}

	srv = &web.Server{E: eng, Health: hl, Notify: disp, State: st, Auth: au, Router: router, Receiver: receiver, Sender: sender,
		Runner: runner, Plugins: plugins, Exporters: exporters, Cfg: cfg, CfgChannels: cfg.Notifications.Channels, ReloadAlerts: reloadAlerts, Started: time.Now(), Push: pusher}

	// AI assistant, scheduled reports and the MCP server
	tools := ai.NewToolbox(eng, hl)
	srv.AI = ai.New(tools, ai.NewStore(filepath.Join(cfg.DataDir, "ai")), web.EffectiveAISettings(cfg, st))
	loadRuns, saveRuns := web.ReportRuns(st)
	srv.Reports = &ai.Scheduler{A: srv.AI, Schedules: func() []ai.Schedule { return web.ReportSchedules(cfg, st) },
		Deliver: srv.DeliverReport, LoadRuns: loadRuns, SaveRuns: saveRuns,
		Caller: srv.ReportCaller()}
	go srv.Reports.Loop(ctx)
	if config.On(cfg.AI.MCP.Enabled, true) {
		srv.MCP = &ai.MCPServer{Tools: tools, Version: sysinfo.Version, Audit: srv.AuditMCP}
	}
	if ok, why := srv.AI.Ready(); ok {
		log.Printf("ai: assistant ready (%s, %s)", srv.AI.Settings().Provider, srv.AI.Settings().Model)
	} else {
		log.Printf("ai: %s", why)
	}
	hs := &http.Server{Addr: cfg.Web.Listen, Handler: srv.Handler(), ReadHeaderTimeout: 15 * time.Second}
	go func() {
		log.Printf("dashboard listening on %s", cfg.Web.Listen)
		var err error
		if cfg.Web.TLSCert != "" {
			err = hs.ListenAndServeTLS(cfg.Web.TLSCert, cfg.Web.TLSKey)
		} else {
			err = hs.ListenAndServe()
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("web: %v", err)
		}
	}()

	var nds *http.Server
	if l := cfg.NetdataAPI.Listen; l != "" {
		nds = &http.Server{Addr: l, Handler: srv.NetdataHandler(), ReadHeaderTimeout: 15 * time.Second}
		go func() {
			log.Printf("netdata api: listening on %s", l)
			var err error
			if cfg.Web.TLSCert != "" {
				err = nds.ListenAndServeTLS(cfg.Web.TLSCert, cfg.Web.TLSKey)
			} else {
				err = nds.ListenAndServe()
			}
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("netdata api: %v (still served under /netdata/ on %s)", err, cfg.Web.Listen)
			}
		}()
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Print("shutting down")
	cancel()
	close(stop)
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	hs.Shutdown(sctx)
	if nds != nil {
		nds.Shutdown(sctx)
	}
	scancel()
	runner.Wait()
	if statsd != nil {
		statsd.Close()
	}
	plugins.Stop()
	eng.SaveMeta(true)
	store.Close()
	log.Print("bye")
}

// newPusher sets up push notifications with the agent's VAPID keys,
// created on first start and kept in the state.
func newPusher(cfg *config.Config, st *state.Store, au *auth.Auth, disp *notify.Dispatcher) *notify.Pusher {
	var keys webpush.Keys
	if raw := st.Extra("webpush"); len(raw) > 0 {
		json.Unmarshal(raw, &keys)
	}
	if !keys.Valid() {
		k, err := webpush.GenerateKeys()
		if err != nil {
			log.Printf("push: %v", err)
			return nil
		}
		keys = k
		if err := st.PutExtra("webpush", keys); err != nil {
			log.Printf("push: saving keys: %v", err)
		}
	}
	subject := cfg.Push.Subject
	if subject == "" {
		if strings.HasPrefix(cfg.Web.PublicURL, "https://") {
			subject = cfg.Web.PublicURL
		} else {
			h, _ := os.Hostname()
			subject = "mailto:vitals@" + h
		}
	}
	p := notify.NewPusher(st, keys, subject, disp)
	p.Allowed = func(user string) bool {
		if !au.Enabled {
			return true
		}
		u, ok := st.User(user)
		return ok && !u.Disabled
	}
	return p
}
