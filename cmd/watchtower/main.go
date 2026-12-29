// Command watchtower is the collector: it takes pushes from agents, stores them and serves the dashboard.
//
//	watchtower [flags]                      run the collector
//	watchtower admin invite <email> [role]  print a one-time sign-in link that creates the person
//	watchtower admin enrollment-code <group>
//	watchtower admin group-key <group> [ttl]
//	watchtower admin minter <name>
//	watchtower admin app-token <name>     a token for an app that pushes JSON as the source <name>
//	watchtower admin deploy-token <name>  a token for a deploy tool to open and close deployment windows
//	watchtower admin deploy-hook <target> --url URL [--timeout 30s] [--on-timeout proceed|hold] [--allow-http]
//	                                      a hook a window for <target> calls before the deploy restarts anything
//	watchtower admin deploy-hooks [target]  list them; watchtower admin deploy-hook-delete <id> removes one
//	watchtower admin read-token <name> [--scopes sources,deployments,history,alarms] [--targets t1,t2] [--groups g1,g2]
//	                                      a token that may only read: the fleet's sources and their status
//	                                      (the default), deployment windows, of these targets only, history
//	                                      and alarms, of these groups' sources only
//	watchtower admin retire <source> [--reason replaced|removed] [--force]
//	                                      take a host that stopped for good without a goodbye off the fleet,
//	                                      through the running collector at --origin
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/brand"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/deploy"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/ec2watch"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/ecsimport"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/rollup"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/sso"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/status"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/tenant"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/web"
)

var version = "dev"

// commit is the git commit the binary was built from, which go build stamps in when it builds inside a
// checkout, with "-modified" when the tree had uncommitted changes. Empty when there was no checkout.
func commit() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	var rev, modified string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value
		}
	}
	if rev != "" && modified == "true" {
		rev += "-modified"
	}
	return rev
}

type config struct {
	listen, dataDir, origin string
	retention               time.Duration
	tlsCert, tlsKey         string
	acmeDomain, acmeEmail   string
	acmeAliases             string
	acmeDirectory           string
	smtpAddr, smtpFrom      string
	smtpUser                string
	smtpInsecure            bool
	sesRegion               string
	rulesFile               string
	checkRules              *string // --check-rules' file, nil without the flag
	orgs, signup            bool
	hooksPrivate            bool
	orgSources, orgSeries   int
	adminOrg                int64
	agentReleases           string
	brandDir                string
	statusDomain            string
	debugListen             string
	ingestSlots             int
	memoryEvery             time.Duration
	oidcIssuer, oidcClient  string
	oidcName, oidcSilent    string
	oidcMFA                 bool
	oidcMFAACR              string
}

func main() {
	var c config
	fs := flag.NewFlagSet("watchtower", flag.ExitOnError)
	showVersion := fs.Bool("version", false, "print the version and exit")
	fs.StringVar(&c.listen, "listen", "127.0.0.1:7700", "address to serve on")
	fs.StringVar(&c.dataDir, "data", "data", "directory for the TSDB and the auth database")
	fs.StringVar(&c.origin, "origin", "http://localhost:7700", "public origin people and agents use, such as https://watchtower.example.com")
	fs.DurationVar(&c.retention, "retention", 72*time.Hour, "how long raw samples are kept")
	fs.StringVar(&c.tlsCert, "tls-cert", "", "certificate file; with --tls-key, serve HTTPS")
	fs.StringVar(&c.tlsKey, "tls-key", "", "key file for --tls-cert")
	fs.StringVar(&c.acmeDomain, "acme-domain", "", "get and renew a certificate for this name from Let's Encrypt (TLS-ALPN-01, on --listen, which must be reached as :443)")
	fs.StringVar(&c.acmeAliases, "acme-alias", "", "other names to answer on, comma-separated, such as an old name during a move: each gets a certificate, agents and API clients keep working there, a browser opening a page there is sent to --origin, and each hour the log counts the requests each one had")
	fs.StringVar(&c.acmeEmail, "acme-email", "", "contact address given to the ACME CA (optional)")
	fs.StringVar(&c.acmeDirectory, "acme-directory", "", "ACME directory URL; empty for Let's Encrypt production")
	fs.StringVar(&c.smtpAddr, "smtp", "", "SMTP server host:port for sign-in links and invites")
	fs.StringVar(&c.smtpFrom, "smtp-from", "watchtower@localhost", "From address of the collector's email, by SMTP or SES")
	fs.StringVar(&c.smtpUser, "smtp-user", "", "SMTP username; the password is read from WATCHTOWER_SMTP_PASSWORD")
	fs.BoolVar(&c.smtpInsecure, "smtp-insecure", false, "allow SMTP without STARTTLS, for a local stand-in only")
	fs.StringVar(&c.sesRegion, "ses-region", "", "send email through Amazon SES's API in this region with the host's AWS credentials, instead of --smtp")
	fs.StringVar(&c.rulesFile, "rules", "", "alarm rules and probes, YAML; empty for none")
	// A flag, not a subcommand: a release without it exits 2 on an unknown flag, but takes an unknown word
	// for nothing and starts a collector.
	fs.Func("check-rules", "check a rules `file` as --rules reads it and exit, starting nothing: 0 if the collector would accept it, 1 if not (a release without this flag exits 2)", func(path string) error {
		c.checkRules = &path
		return nil
	})
	fs.Int64Var(&c.adminOrg, "org", 1, "for admin commands: the organization they act in (watchtower admin orgs lists them)")
	fs.StringVar(&c.agentReleases, "agent-releases", "/usr/local/share/watchtower/agents", "directory of agent tarballs and their SHA256SUMS the collector offers its agents (install.sh puts the release's there)")
	fs.StringVar(&c.brandDir, "brand", "", "directory with the collector's own name and art (brand.json, logo-light.svg, logo-dark.svg, icon.svg, apple-touch-icon.png, icon-192.png, icon-512.png, icon-maskable-512.png); default <data>/brand when it exists")
	fs.StringVar(&c.statusDomain, "org-domain", "", "give each organization but the home one its own address, <handle>.<this domain> (such as watchtower.example.com), where its people sign in and its status page is /status; needs a wildcard DNS record, and with --acme-domain each address gets its own certificate on first visit")
	fs.StringVar(&c.statusDomain, "status-domain", "", "the old name of --org-domain")
	fs.BoolVar(&c.orgs, "orgs", false, "let people make organizations of their own, each apart from the others")
	fs.BoolVar(&c.signup, "signup", false, "with --orgs, let anyone make an organization with a confirmed email address")
	fs.BoolVar(&c.hooksPrivate, "deploy-hooks-private", false, "let deploy hooks call loopback and private addresses, and over plain http, for a collector beside the services it deploys; not with --signup, as any organization's admin could then reach the collector's network")
	fs.IntVar(&c.orgSources, "org-max-sources", 50, "with --orgs, how many sources each organization but the home one may have")
	fs.IntVar(&c.orgSeries, "org-max-series", 20000, "with --orgs, how many series each organization but the home one may have in memory")
	fs.StringVar(&c.debugListen, "debug-listen", "127.0.0.1:6060", "loopback address to serve Go's profiles on (/debug/pprof/); empty for none")
	fs.IntVar(&c.ingestSlots, "ingest-slots", 0, "agent pushes read and stored at once; more wait up to 2 s, then get 503 and retry (0: two per CPU, at least 4)")
	fs.StringVar(&c.oidcIssuer, "oidc-issuer", "", "offer sign-in through this OpenID Connect provider (its issuer URL) to people who link their account to it; the client secret is read from WATCHTOWER_OIDC_CLIENT_SECRET, and the provider must allow <origin>/auth/sso/callback as a redirect URI")
	fs.StringVar(&c.oidcClient, "oidc-client-id", "", "with --oidc-issuer, the client id the provider gave the collector")
	fs.StringVar(&c.oidcName, "oidc-name", "", "with --oidc-issuer, the provider's name on the sign-in page (default: the issuer's host)")
	fs.BoolVar(&c.oidcMFA, "oidc-require-mfa", true, "with --oidc-issuer, refuse a sign-in whose ID token shows no second factor (see --oidc-mfa-acr)")
	fs.StringVar(&c.oidcMFAACR, "oidc-mfa-acr", "", "with --oidc-issuer, the acr values, comma-separated, that show a second factor; empty: an amr holding \"mfa\" shows one")
	fs.StringVar(&c.oidcSilent, "oidc-silent", "linked", "with --oidc-issuer, when an unauthenticated visit first tries the provider with prompt=none: linked (browsers that linked or signed in with it before), always, or off")
	fs.DurationVar(&c.memoryEvery, "memory-log", 5*time.Minute, "how often to log memory use and what holds it; 0 for never")

	args := os.Args[1:]
	if len(args) > 0 && args[0] == "admin" {
		fs.Parse(args[1:])
		if err := admin(c, fs.Args()); err != nil {
			fmt.Fprintln(os.Stderr, "watchtower admin:", err)
			os.Exit(1)
		}
		return
	}
	fs.Parse(args)
	if *showVersion {
		fmt.Println(version)
		return
	}
	if c.checkRules != nil {
		rules, err := alarm.LoadRules(*c.checkRules)
		if err != nil {
			fmt.Fprintln(os.Stderr, "watchtower: rules refused:", err)
			os.Exit(1)
		}
		fmt.Printf("ok: %s, %s\n", count(len(rules.Rules), "rule"), count(len(rules.Probes.HTTP)+len(rules.Probes.SQL), "check"))
		return
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(logger, c); err != nil {
		logger.Error("watchtower", "err", err)
		os.Exit(1)
	}
}

func count(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return strconv.Itoa(n) + " " + what
}

func (c config) authService() (*auth.Service, error) {
	if err := os.MkdirAll(c.dataDir, 0o700); err != nil {
		return nil, err
	}
	db, err := auth.OpenDB(filepath.Join(c.dataDir, "auth.db"))
	if err != nil {
		return nil, err
	}
	var sender mail.Sender = noMail{}
	if c.sesRegion != "" && c.smtpAddr != "" {
		return nil, errors.New("--ses-region and --smtp are exclusive")
	}
	if c.sesRegion != "" {
		ses, err := mail.NewSES(context.Background(), c.sesRegion, c.smtpFrom)
		if err != nil {
			return nil, err
		}
		sender = ses
	}
	if c.smtpAddr != "" {
		sender = mail.SMTP{Addr: c.smtpAddr, From: c.smtpFrom, Username: c.smtpUser,
			Password: os.Getenv("WATCHTOWER_SMTP_PASSWORD"), RequireTLS: !c.smtpInsecure}
	}
	return &auth.Service{DB: db, BaseURL: c.origin, Mail: sender}, nil
}

// ssoClient is the OpenID Connect provider from the --oidc flags, or nil without --oidc-issuer.
func (c config) ssoClient() (*sso.Client, error) {
	if c.oidcIssuer == "" {
		if c.oidcClient != "" {
			return nil, errors.New("--oidc-client-id needs --oidc-issuer")
		}
		return nil, nil
	}
	secret := os.Getenv("WATCHTOWER_OIDC_CLIENT_SECRET")
	if c.oidcClient == "" || secret == "" {
		return nil, errors.New("--oidc-issuer needs --oidc-client-id and WATCHTOWER_OIDC_CLIENT_SECRET")
	}
	return sso.New(sso.Config{Issuer: c.oidcIssuer, ClientID: c.oidcClient, ClientSecret: secret, Name: c.oidcName,
		RedirectURL: strings.TrimSuffix(c.origin, "/") + "/auth/sso/callback", SecondFactor: c.oidcMFA,
		SecondFactorACR: commaList(c.oidcMFAACR), Silent: sso.Silent(c.oidcSilent)})
}

type noMail struct{}

func (noMail) Send(mail.Message) error {
	return errors.New("no mail configured (--smtp or --ses-region)")
}

func admin(c config, args []string) error {
	if len(args) == 1 && args[0] == "orgs" {
		svc, err := c.authService()
		if err != nil {
			return err
		}
		defer svc.DB.Close()
		orgs, err := svc.AllOrgs()
		if err != nil {
			return err
		}
		for _, o := range orgs {
			fmt.Printf("%d\t%s\t%d members\n", o.ID, o.Name, o.Members)
		}
		return nil
	}
	if len(args) < 2 && (len(args) == 0 || args[0] != "deploy-hooks") {
		return errors.New("usage: watchtower admin [--data DIR --origin URL --org ID] invite <email> [admin|viewer] | enrollment-code <group> | group-key <group> [ttl] | minter <name> | app-token <name> | deploy-token <name> | deploy-hook <target> --url URL [--timeout 30s] [--on-timeout proceed|hold] [--allow-http] | deploy-hooks [target] | deploy-hook-delete <id> | read-token <name> [--scopes sources,deployments,history,alarms] [--targets t1,t2] [--groups g1,g2] | retire <source> [--reason replaced|removed] [--force] | orgs")
	}
	svc, err := c.authService()
	if err != nil {
		return err
	}
	defer svc.DB.Close()
	if c.adminOrg > 1 {
		// Another organization: its own database beside the collector's, with the shared people.
		if _, err := svc.OrgName(c.adminOrg); err != nil {
			return fmt.Errorf("organization %d: %w", c.adminOrg, err)
		}
		db, err := auth.OpenDB(filepath.Join(c.dataDir, "orgs", strconv.FormatInt(c.adminOrg, 10)+".db"))
		if err != nil {
			return err
		}
		defer db.Close()
		svc = &auth.Service{DB: db, PeopleDB: svc.DB, Org: c.adminOrg, BaseURL: svc.BaseURL, Mail: svc.Mail}
	}
	switch args[0] {
	case "invite":
		role := auth.Admin
		if len(args) > 2 {
			role = auth.Role(args[2])
		}
		link, err := svc.Invite("host admin", args[1], role, false)
		if err != nil {
			return err
		}
		fmt.Println(link)
	case "enrollment-code":
		code, err := svc.CreateEnrollmentCode("host admin", args[1])
		if err != nil {
			return err
		}
		fmt.Println(code)
	case "group-key":
		ttl := 30 * 24 * time.Hour
		if len(args) > 2 {
			if ttl, err = time.ParseDuration(args[2]); err != nil {
				return err
			}
		}
		key, _, err := svc.CreateGroupKey("host admin", args[1], ttl)
		if err != nil {
			return err
		}
		fmt.Println(key)
	case "minter":
		token, _, err := svc.CreateMinterToken("host admin", args[1])
		if err != nil {
			return err
		}
		fmt.Println(token)
	case "app-token":
		token, err := svc.CreateAppToken("host admin", args[1])
		if err != nil {
			return err
		}
		fmt.Println(token)
	case "read-token":
		fs := flag.NewFlagSet("read-token", flag.ContinueOnError)
		scopes := fs.String("scopes", "", "what it may read, comma-separated: sources, deployments, history, alarms (default sources)")
		targets := fs.String("targets", "", "the deployment targets it may read, comma-separated (default every one)")
		groups := fs.String("groups", "", "the source groups it may read, comma-separated (default every one)")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("read-token: unexpected %q", fs.Arg(0))
		}
		token, _, err := svc.CreateReadToken("host admin", args[1], commaList(*scopes), commaList(*targets), commaList(*groups))
		if err != nil {
			return err
		}
		fmt.Println(token)
	case "deploy-token":
		token, _, err := svc.CreateDeployToken("host admin", args[1])
		if err != nil {
			return err
		}
		fmt.Println(token)
	case "retire":
		fs := flag.NewFlagSet("retire", flag.ContinueOnError)
		reason := fs.String("reason", store.RetiredReplaced, "why it is gone: replaced or removed")
		force := fs.Bool("force", false, "retire it even if it reported in the last 5 minutes, as a host stopped a moment ago did")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("retire: unexpected %q", fs.Arg(0))
		}
		out, err := retire(svc, args[1], *reason, *force)
		if err != nil {
			return err
		}
		fmt.Println(out)
	case "deploy-hook":
		fs := flag.NewFlagSet("deploy-hook", flag.ContinueOnError)
		hookURL := fs.String("url", "", "the URL to call, https")
		timeout := fs.Duration("timeout", deploy.DefaultHookTimeout, "how long a window waits for it to answer, 1s to 5m")
		onTimeout := fs.String("on-timeout", deploy.HookProceed, "when it does not answer in time: proceed, or hold to name it in hooks_failed for the deploy tool")
		allowHTTP := fs.Bool("allow-http", false, "allow a plain http URL, which the collector calls only with --deploy-hooks-private")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("deploy-hook: unexpected %q", fs.Arg(0))
		}
		if *timeout%time.Second != 0 {
			return errors.New("deploy-hook: --timeout must be whole seconds")
		}
		h, secret, err := deploy.AddHook(svc.DB, time.Now(), "host admin", deploy.HookRequest{Target: args[1], URL: *hookURL,
			TimeoutSeconds: int(*timeout / time.Second), OnTimeout: *onTimeout}, *allowHTTP)
		if err != nil {
			return err
		}
		svc.Audit("host admin", "deploy hook added", fmt.Sprintf("%s for %s: %s", h.ID, h.Target, h.URL))
		fmt.Printf("hook %s for %s\nsecret %s\n", h.ID, h.Target, secret)
	case "deploy-hooks":
		target := ""
		if len(args) > 1 {
			target = args[1]
		}
		hooks, err := deploy.ListHooks(svc.DB, target)
		if err != nil {
			return err
		}
		for _, h := range hooks {
			fmt.Printf("%s\t%s\t%s\t%ds\t%s\n", h.ID, h.Target, h.URL, h.TimeoutSeconds, h.OnTimeout)
		}
	case "deploy-hook-delete":
		h, err := deploy.DeleteHook(svc.DB, args[1])
		if err != nil {
			return err
		}
		svc.Audit("host admin", "deploy hook deleted", fmt.Sprintf("%s for %s: %s", h.ID, h.Target, h.URL))
		fmt.Println("deleted", h.ID)
	default:
		return fmt.Errorf("unknown admin command %q", args[0])
	}
	return nil
}

func run(logger *slog.Logger, c config) error {
	if limit, from := memoryLimit("/"); limit > 0 {
		logger.Info("memory limit", "mb", limit>>20, "from", from)
	}
	svc, err := c.authService()
	if err != nil {
		return err
	}
	defer svc.DB.Close()
	wa, err := api.NewWebAuthn(c.origin)
	if err != nil {
		return err
	}
	if c.signup && !c.orgs {
		return errors.New("--signup needs --orgs")
	}
	if c.signup && c.hooksPrivate {
		return errors.New("--deploy-hooks-private cannot be used with --signup")
	}
	if c.brandDir == "" {
		c.brandDir = filepath.Join(c.dataDir, "brand")
	}
	b, err := brand.Load(c.brandDir)
	if err != nil {
		return fmt.Errorf("brand: %w", err)
	}
	ssoClient, err := c.ssoClient()
	if err != nil {
		return err
	}
	reg := &tenant.Registry{SSO: ssoClient, Brand: b, Domain: c.statusDomain, Dir: c.dataDir, People: svc.DB, BaseURL: svc.BaseURL, Mail: svc.Mail, WebAuthn: wa, Origin: c.origin,
		RawRetention: c.retention, UI: web.Handler(), Logger: logger, Multi: c.orgs, SignUp: c.signup, DeployHooksPrivate: c.hooksPrivate,
		Limits: &api.Limits{Sources: c.orgSources, Series: c.orgSeries}, Version: version, Commit: commit(), AgentReleases: c.agentReleases,
		Ingest: api.NewIngestGate(c.ingestSlots)}
	opts := store.DefaultOptions()
	opts.Retention = c.retention
	opts.Logger = logger
	opts.OnStored = func(source string, batches []*pb.Batch) {
		if t := reg.Home(); t != nil {
			t.Hub.Stored(source, batches)
		}
	}
	opts.OnStoredOrg = reg.Stored
	opts.OnName = reg.Named
	st, err := store.Open(filepath.Join(c.dataDir, "tsdb"), opts)
	if err != nil {
		return err
	}
	defer st.Close()
	minute, err := rollup.OpenTier(filepath.Join(c.dataDir, "minute"), "minute", time.Minute, rollup.MinuteRetention, 2*time.Hour, 24*time.Hour, logger)
	if err != nil {
		return err
	}
	defer minute.Close()
	hour, err := rollup.OpenTier(filepath.Join(c.dataDir, "hour"), "hour", time.Hour, rollup.HourRetention, rollup.HourBlock, 31*24*time.Hour, logger)
	if err != nil {
		return err
	}
	defer hour.Close()

	rules := &alarm.Rules{}
	if c.rulesFile != "" {
		if rules, err = alarm.LoadRules(c.rulesFile); err != nil {
			return err
		}
	}
	reg.Store, reg.Minute, reg.Hour, reg.HomeRules, reg.HomeECSTasks = st, minute, hour, rules, ecsTasksDB(rules, svc.DB)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := reg.Start(ctx); err != nil {
		return err
	}
	defer reg.Close()
	tlsCfg, err := c.tlsConfig(func(slug string) bool {
		_, err := status.OrgForSlug(svc.DB, slug)
		return err == nil
	})
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", c.listen)
	if err != nil {
		return err
	}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	// Agents talk HTTP/2 without TLS when the collector sits behind a local TLS proxy or in tests.
	protocols.SetUnencryptedHTTP2(true)
	aliases := newAliasCounts(aliasHosts(c.acmeAliases, c.acmeDomain))
	srv := &http.Server{
		Handler:           withAliases(reg.Handler(), c.origin, aliases),
		Protocols:         &protocols,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       5 * time.Minute,
	}

	if c.debugListen != "" {
		if err := debugServer(ctx, c.debugListen, logger); err != nil {
			return err
		}
	}
	if c.memoryEvery > 0 {
		go reportMemory(ctx, logger, c.memoryEvery, func() []any {
			return []any{"head_series", st.HeadSeries(), "minute_head_series", minute.HeadSeries(),
				"hour_head_series", hour.HeadSeries(), "live_sources", reg.LiveSources(),
				"ingest_in_flight", reg.Ingest.InFlight(), "ingest_refused", reg.Ingest.Refused()}
		})
	}
	if len(aliases.hosts) > 0 {
		go reportAliases(ctx, logger, time.Hour, aliases)
	}
	roller := &rollup.Roller{Raw: st, Minute: minute, Hour: hour, Delay: rollup.DefaultDelay, Now: time.Now, Logger: logger}
	go roller.Loop(ctx, time.Minute)
	if imp := rules.Imports.ECS; imp != nil {
		im, err := newECSImporter(ctx, st, svc.DB, *imp, logger)
		if err != nil {
			return fmt.Errorf("ecs import: %w", err)
		}
		logger.Info("ecs import", "region", im.region, "every", time.Duration(imp.Every), "clusters", imp.Clusters, "tasks", imp.Tasks)
		go im.Run(ctx)
	}
	if imp := rules.Imports.EC2; imp != nil {
		home := reg.Home()
		if home == nil {
			return errors.New("ec2 watch: the home organization is not running")
		}
		opts := []func(*awsconfig.LoadOptions) error{awsconfig.WithEC2IMDSRegion()}
		if imp.Region != "" {
			opts = []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(imp.Region)}
		}
		cfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
		if err != nil {
			return fmt.Errorf("ec2 watch: %w", err)
		}
		if cfg.Region == "" {
			return errors.New("ec2 watch: no AWS region: set imports.ec2.region in the rules file")
		}
		w := &ec2watch.Watcher{DB: home.DB, Store: home.Store, Retired: home.Retired, EC2: ec2.NewFromConfig(cfg), Every: time.Duration(imp.Every), Logger: logger}
		logger.Info("ec2 watch", "region", cfg.Region, "every", time.Duration(imp.Every))
		go w.Run(ctx)
	}
	errc := make(chan error, 1)
	go func() {
		if tlsCfg != nil {
			errc <- srv.ServeTLS(ln, "", "")
		} else {
			errc <- srv.Serve(ln)
		}
	}()
	logger.Info("watchtower listening", "addr", ln.Addr().String(), "origin", c.origin, "aliases", aliases.hosts, "data", c.dataDir, "version", version, "orgs", c.orgs, "signup", c.signup)
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}

// commaList splits a flag's comma-separated list, dropping blanks.
func commaList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

type ecsImporter struct {
	*ecsimport.Importer
	region string
}

// newECSImporter reads ECS and CloudWatch with the collector's own AWS credentials (the instance role on
// EC2), in the rules file's region or else the instance's own, from the metadata service.
func newECSImporter(ctx context.Context, st *store.Store, db *sql.DB, imp alarm.ECSImport, logger *slog.Logger) (*ecsImporter, error) {
	opts := []func(*awsconfig.LoadOptions) error{awsconfig.WithEC2IMDSRegion()}
	if imp.Region != "" {
		opts = []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(imp.Region)}
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, err
	}
	if cfg.Region == "" {
		return nil, errors.New("no AWS region: set imports.ecs.region in the rules file")
	}
	return &ecsImporter{region: cfg.Region, Importer: &ecsimport.Importer{
		Store: st, DB: db, Series: st, ECS: ecs.NewFromConfig(cfg), CloudWatch: cloudwatch.NewFromConfig(cfg), Config: imp, Logger: logger,
	}}, nil
}

// ecsTasksDB is the database the tasks view reads when the ECS import tracks standalone tasks, else nil.
func ecsTasksDB(rules *alarm.Rules, db *sql.DB) *sql.DB {
	if e := rules.Imports.ECS; e != nil && len(e.Tasks) > 0 {
		return db
	}
	return nil
}
