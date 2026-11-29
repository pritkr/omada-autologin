package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"
)

var (
	version   = "dev"
	verbose   bool
	logToFile = true
)

type app struct {
	cfg       *Config
	cfgPath   string
	dir       string
	state     *stateStore
	log       *Logger
	usernames usernameRotator

	// Network recovery bookkeeping for the daemon loop.
	lastNetFP       string
	lastNetMAC      string
	lastWiFiAttempt time.Time
	wifiFailures    int
	netChanged      bool
	lastCheckErr    string
}

type onceOptions struct {
	force   bool
	dryRun  bool
	url     string
	verbose bool
}

// checkOutcome tells the daemon loop whether the network is healthy and
// whether a login attempt actually ran.
type checkOutcome struct {
	Online    bool
	Attempted bool
	LoggedIn  bool
	Skipped   bool
}

func main() {
	os.Exit(runCLI(os.Args[1:]))
}

func runCLI(args []string) int {
	if len(args) == 0 {
		// One command, no parameters: configure if needed, check the portal,
		// and install/start the daemon.
		return cmdSetup(nil)
	}
	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "help", "-h", "--help":
		printUsage(os.Stdout)
		return 0
	case "version", "-v", "--version":
		fmt.Printf("%s %s\n", appName, version)
		return 0
	case "setup":
		return cmdSetup(rest)
	case "init":
		return cmdInit(rest)
	case "once", "login":
		return cmdOnce(cmd, rest)
	case "run":
		return cmdRun(rest)
	case "status":
		return cmdStatus(rest)
	case "discover":
		return cmdDiscover(rest)
	case "randomize":
		return cmdRandomize(rest)
	case "wifi":
		return cmdWiFi(rest)
	case "install":
		return cmdInstall(rest)
	case "uninstall":
		return cmdUninstall(rest)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		printUsage(os.Stderr)
		return 2
	}
}

func printUsage(w *os.File) {
	fmt.Fprintf(w, `%s — keep an Omada captive-portal session alive

Usage:
  %s                        set up and start (no parameters needed)
  %s setup [--password P] [--host H] [--username U] [--random-only | --fixed]
            [--portal-url URL] [--interval SECONDS] [--force]
            [--no-login] [--no-service]
  %s init [--username U] [--password P] [--host H] [--force]
            [--random-range 001-112 | --fixed | --random-only]
            [--rotate-last N --rotate-min A --rotate-max B]
  %s once [--force] [--dry-run] [--url PORTAL_URL]
  %s login [--url PORTAL_URL] [--dry-run]
  %s run [--interval SECONDS]
  %s status [--json]
  %s discover
  %s randomize [--range 001-112 | --off]
  %s wifi [status [--json] | scan | connect SSID [--force] | on | off |
            add SSID | remove SSID] [--config PATH]
  %s install [--interval SECONDS]
  %s uninstall
  %s version

Running with no arguments does everything: it creates the config if needed,
checks the portal, then installs and starts the background daemon. setup is
the explicit form of the same command. Pass --password and --username (or
--random-only) for a fully non-interactive first run. On an existing config
setup only changes the flags you pass, and asks for --force first so a
credential is never replaced silently.

New configs rotate the last three digits of the username (001-112) by
default. setup and init ask for the username prefix; pass --random-only to
use bare generated numbers instead. Pass --fixed to disable rotation, or
--username to skip the prompt. Use randomize to change an existing config.

Common flags:
  --config PATH   use a different config file
  --verbose       also write log lines to stderr

Config (created by setup or init):
  %s

Docs: https://github.com/pritkr/omada-autologin
`, appName, appName, appName, appName, appName, appName, appName, appName, appName, appName, appName, appName, appName, appName, configLocationHint())
}

func configLocationHint() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "omada-autologin/config.json"
	}
	return filepath.Join(dir, appName, "config.json")
}

func newFlagSet(name string) (*flag.FlagSet, *string, *bool) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	cfg := fs.String("config", "", "config file path")
	v := fs.Bool("verbose", false, "log to stderr too")
	return fs, cfg, v
}

// finishFlags applies the global flags and rejects stray operands. Commands
// differ in which flags they accept, but none of them takes positional
// arguments apart from the wifi subcommands, which parse their own operands.
func finishFlags(fs *flag.FlagSet, cfg *string, v *bool) bool {
	flagConfig = *cfg
	verbose = *v
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument %q\n", fs.Arg(0))
		return false
	}
	return true
}

func openApp() (*app, error) {
	path, err := configPath()
	if err != nil {
		return nil, err
	}
	cfg, err := loadConfig(path)
	if err != nil {
		return nil, err
	}
	dir, err := stateDir()
	if err != nil {
		return nil, err
	}
	st, err := newStateStore(dir)
	if err != nil {
		return nil, fmt.Errorf("prepare state directory: %w", err)
	}
	logPath := ""
	if logToFile {
		logPath = filepath.Join(dir, appName+".log")
	}
	log, err := newLogger(logPath, verbose)
	if err != nil {
		return nil, err
	}
	return &app{cfg: cfg, cfgPath: path, dir: dir, state: st, log: log}, nil
}

func (a *app) close() {
	_ = a.log.Close()
}

// cmdSetup is the one-command path: create the config if needed, verify the
// portal once, then install and start the background daemon.
func cmdSetup(args []string) int {
	fs, cfgFlag, verboseFlag := newFlagSet("setup")
	username := fs.String("username", "", "portal username / registration number (required unless --random-only)")
	password := fs.String("password", "", "portal password")
	host := fs.String("host", "", "portal host or IP (default 192.168.1.3)")
	portalURL := fs.String("portal-url", "", "optional last-known-good portal entry URL")
	interval := fs.Int("interval", 0, "seconds between checks")
	randomOnly := fs.Bool("random-only", false, "send only the generated suffix as the username")
	fixed := fs.Bool("fixed", false, "keep the username exactly as given (disable suffix rotation)")
	force := fs.Bool("force", false, "apply changes to an existing config")
	noLogin := fs.Bool("no-login", false, "skip the initial login test")
	noService := fs.Bool("no-service", false, "configure and test, but do not install the daemon")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !finishFlags(fs, cfgFlag, verboseFlag) {
		return 2
	}
	if !*noService {
		if err := requireNonRoot(); err != nil {
			return fail(err)
		}
	}
	if *fixed && *randomOnly {
		return fail(errors.New("--fixed cannot be combined with --random-only"))
	}

	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	changesConfig := set["username"] || set["password"] || set["host"] ||
		set["portal-url"] || set["random-only"] || set["fixed"]

	path, err := configPath()
	if err != nil {
		return fail(err)
	}

	child := []string{"--config", path}
	if verbose {
		child = append(child, "--verbose")
	}

	configExists := false
	if _, err := os.Stat(path); err == nil {
		configExists = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return fail(fmt.Errorf("check config: %w", err))
	}

	if !configExists {
		if *password == "" && !term.IsTerminal(int(os.Stdin.Fd())) {
			return fail(errors.New("password is required: run in a terminal, or use `setup --password P` for non-interactive setup"))
		}
		initArgs := append([]string{}, child...)
		// --force also skips init's optional portal-URL prompt; setup has an
		// explicit --portal-url flag instead.
		initArgs = append(initArgs, "--force")
		if set["password"] {
			initArgs = append(initArgs, "--password", *password)
		}
		if set["username"] {
			initArgs = append(initArgs, "--username", *username)
		}
		if set["random-only"] {
			initArgs = append(initArgs, "--random-only")
		}
		if *fixed {
			initArgs = append(initArgs, "--fixed")
		}
		if set["host"] {
			h := strings.TrimSpace(*host)
			if h == "" {
				return fail(errors.New("--host cannot be empty"))
			}
			initArgs = append(initArgs, "--host", h)
		}
		if set["portal-url"] {
			initArgs = append(initArgs, "--portal-url", *portalURL)
		}
		if code := cmdInitWithHints(initArgs, false); code != 0 {
			return code
		}
	} else {
		if changesConfig {
			c, err := readConfig(path)
			if err != nil {
				return fail(err)
			}
			before := cloneConfig(c)
			if err := applyConfigChanges(c, *username, *password, *host, *portalURL, *randomOnly, *fixed, set); err != nil {
				return fail(err)
			}
			switch {
			case reflect.DeepEqual(before, c):
				// The same values were supplied again: this is a plain
				// "apply and restart" run, not an overwrite.
				fmt.Printf("using existing config %s\n", path)
			case !*force:
				return fail(fmt.Errorf("config already exists at %s; pass --force to change username, password, host, portal URL, or username rotation", path))
			default:
				if err := saveConfig(path, c); err != nil {
					return fail(err)
				}
				fmt.Printf("updated %s\n", path)
			}
		} else {
			fmt.Printf("using existing config %s\n", path)
		}
	}

	if *interval > 0 {
		c, err := readConfig(path)
		if err != nil {
			return fail(err)
		}
		c.IntervalSeconds = *interval
		if err := saveConfig(path, c); err != nil {
			return fail(err)
		}
	}

	// Validate even when the check is skipped: setup must not report success
	// for a config the daemon would refuse to load.
	if _, err := loadConfig(path); err != nil {
		return fail(err)
	}

	checkFailed := false
	if !*noLogin {
		fmt.Println("checking the portal...")
		if code := cmdOnce("once", child); code != 0 {
			checkFailed = true
			if *noService {
				fmt.Fprintln(os.Stderr, "initial check failed; the config was saved, so fix the issue and retry with `status`")
			} else {
				fmt.Fprintln(os.Stderr, "warning: initial check failed; the daemon will retry in the background")
			}
		}
	}

	if *noService {
		fmt.Println("service not installed (--no-service)")
		if checkFailed {
			return 1
		}
		return 0
	}

	if code := cmdInstall(child); code != 0 {
		return code
	}
	fmt.Printf("\nready: %s status\n", appName)
	return 0
}

// cloneConfig copies a config deeply enough for change detection: the slices
// and the rotation pointer are never shared with the original.
func cloneConfig(c *Config) *Config {
	out := *c
	out.PortalHosts = append([]string(nil), c.PortalHosts...)
	out.CheckURLs = append([]string(nil), c.CheckURLs...)
	if c.UsernameRotation != nil {
		r := *c.UsernameRotation
		out.UsernameRotation = &r
	}
	if c.WiFi != nil {
		w := *c.WiFi
		w.SSIDs = append([]string(nil), c.WiFi.SSIDs...)
		out.WiFi = &w
	}
	return &out
}

// applyConfigChanges merges only the flags the user supplied into c. Unrelated
// fields (portal URL, Wi-Fi targets, retry tuning, check URLs) are preserved
// instead of being reset to defaults. Validation happens before the caller
// saves, so a rejected change leaves the file untouched.
func applyConfigChanges(c *Config, username, password, host, portalURL string, randomOnly, fixed bool, set map[string]bool) error {
	if set["username"] {
		c.Username = strings.TrimSpace(username)
		if c.Username == "" {
			return errors.New("--username cannot be empty")
		}
	}
	if set["password"] {
		if password == "" {
			return errors.New("--password cannot be empty")
		}
		c.Password = password
	}
	if set["host"] {
		h := strings.TrimSpace(host)
		if h == "" {
			return errors.New("--host cannot be empty")
		}
		c.PortalHosts = []string{h}
	}
	if set["portal-url"] {
		c.PortalURL = strings.TrimSpace(portalURL)
	}
	if randomOnly {
		if strings.TrimSpace(username) != "" && set["username"] {
			return errors.New("--random-only generates the whole username; remove --username")
		}
		c.Username = ""
		if c.UsernameRotation == nil {
			c.UsernameRotation = defaultConfig().UsernameRotation
		}
		c.UsernameRotation.Enabled = true
		c.UsernameRotation.SuffixOnly = true
	}
	if fixed {
		c.UsernameRotation = nil
	}
	if set["username"] && !randomOnly && c.UsernameRotation != nil {
		// An explicit prefix means this is no longer a suffix-only login.
		c.UsernameRotation.SuffixOnly = false
	}
	if !randomOnly && strings.TrimSpace(c.Username) != "" {
		fixedHint := "--fixed"
		if err := checkRotationUsername(c, fixedHint); err != nil {
			return err
		}
	}
	return nil
}

func cmdInit(args []string) int {
	return cmdInitWithHints(args, true)
}

// cmdInitWithHints lets setup reuse the init flow without printing the manual
// "do this next" steps that setup performs itself.
func cmdInitWithHints(args []string, hints bool) int {
	fs, cfgFlag, verboseFlag := newFlagSet("init")
	username := fs.String("username", "", "portal username / registration number")
	password := fs.String("password", "", "portal password")
	host := fs.String("host", "", "portal host or IP (default 192.168.1.3)")
	portalURL := fs.String("portal-url", "", "optional last-known-good portal entry URL")
	rotateLast := fs.Int("rotate-last", 0, "randomize the last N digits of the username (default 3)")
	rotateMin := fs.Int("rotate-min", 0, "smallest randomized suffix, inclusive (default 1)")
	rotateMax := fs.Int("rotate-max", 0, "largest randomized suffix, inclusive (default: 112 for 3 digits)")
	randomRange := fs.String("random-range", "", "randomized suffix range, e.g. 001-112 (default)")
	fixed := fs.Bool("fixed", false, "keep the username exactly as given (disable suffix rotation)")
	randomOnly := fs.Bool("random-only", false, "generate bare usernames with no prefix (explicit opt-in)")
	force := fs.Bool("force", false, "overwrite an existing config")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !finishFlags(fs, cfgFlag, verboseFlag) {
		return 2
	}

	path, err := configPath()
	if err != nil {
		return fail(err)
	}
	if _, statErr := os.Stat(path); statErr == nil && !*force {
		return fail(fmt.Errorf("config already exists at %s (use --force to overwrite)", path))
	}

	c := defaultConfig()
	if *host != "" {
		c.PortalHosts = []string{*host}
	}
	c.Username = strings.TrimSpace(*username)
	c.Password = *password
	c.PortalURL = strings.TrimSpace(*portalURL)

	customRange := strings.TrimSpace(*randomRange) != ""
	customRotate := *rotateLast != 0 || *rotateMin != 0 || *rotateMax != 0
	switch {
	case *fixed && (customRange || customRotate):
		return fail(errors.New("--fixed cannot be combined with --rotate-last, --rotate-min, --rotate-max or --random-range"))
	case *fixed && *randomOnly:
		return fail(errors.New("--fixed cannot be combined with --random-only"))
	case *randomOnly && strings.TrimSpace(*username) != "":
		return fail(errors.New("--random-only generates the whole username; remove --username"))
	case customRange && customRotate:
		return fail(errors.New("use either --random-range or --rotate-last/--rotate-min/--rotate-max, not both"))
	case *rotateLast < 0:
		return fail(errors.New("--rotate-last cannot be negative"))
	case *rotateLast == 0 && (*rotateMin != 0 || *rotateMax != 0):
		return fail(errors.New("--rotate-min and --rotate-max require --rotate-last"))
	}
	switch {
	case *fixed:
		c.UsernameRotation = nil
	case customRange:
		digits, min, max, err := parseSuffixRange(*randomRange)
		if err != nil {
			return fail(err)
		}
		c.UsernameRotation = &UsernameRotation{Enabled: true, Digits: digits, Min: min, Max: max, SuffixOnly: *randomOnly}
	case *rotateLast > 0:
		min := *rotateMin
		if min == 0 {
			min = 1
		}
		max := *rotateMax
		if max == 0 {
			max = defaultSuffixMaxFor(*rotateLast)
		}
		c.UsernameRotation = &UsernameRotation{Enabled: true, Digits: *rotateLast, Min: min, Max: max, SuffixOnly: *randomOnly}
	default:
		if c.UsernameRotation == nil {
			c.UsernameRotation = &UsernameRotation{Enabled: true, Digits: defaultSuffixDigits, Min: 1, Max: defaultSuffixMax}
		}
		c.UsernameRotation.SuffixOnly = *randomOnly
	}

	interactive := term.IsTerminal(int(os.Stdin.Fd()))
	if interactive && c.Username == "" && !*randomOnly {
		v, err := prompt("Username / registration number: ", false)
		if err != nil {
			return fail(err)
		}
		c.Username = strings.TrimSpace(v)
	}
	if strings.TrimSpace(c.Username) == "" && !*randomOnly {
		return fail(errors.New("username is required; pass --username U, enable --random-only, or run in a terminal to be prompted"))
	}
	if strings.TrimSpace(c.Username) != "" {
		if err := checkRotationUsername(&c, "--fixed"); err != nil {
			return fail(err)
		}
	}
	if interactive && c.Password == "" {
		v, err := prompt("Password: ", true)
		if err != nil {
			return fail(err)
		}
		c.Password = v
	}
	if interactive && *host == "" {
		v, err := prompt("Portal host ["+c.PortalHosts[0]+"]: ", false)
		if err != nil {
			return fail(err)
		}
		if v = strings.TrimSpace(v); v != "" {
			c.PortalHosts = []string{v}
		}
	}
	if interactive && !*force {
		// Offer the current known-good URL as a seed for the fallback path.
		fmt.Println("Optional: paste a portal entry URL (Enter to skip).")
		v, err := prompt("Portal URL: ", false)
		if err != nil {
			return fail(err)
		}
		if v = strings.TrimSpace(v); v != "" {
			c.PortalURL = v
		}
	}
	if err := saveConfig(path, &c); err != nil {
		return fail(err)
	}
	fmt.Printf("wrote %s\n", path)
	if desc := c.UsernameRotation.description(); desc != "" {
		fmt.Printf("username rotation: %s\n", desc)
	}
	if c.Username == "" {
		fmt.Println("username: generated from the rotated suffix (explicit --random-only)")
	}
	if hints {
		fmt.Printf("next: %s once --dry-run\n", appName)
		if os.Geteuid() != 0 {
			fmt.Printf("then: %s install\n", appName)
		}
	}
	return 0
}

func checkRotationUsername(c *Config, fixedHint string) error {
	r := c.UsernameRotation
	if r == nil || !r.Enabled {
		return nil
	}
	if strings.TrimSpace(c.Username) == "" {
		return nil
	}
	digits := r.digitsOrDefault()
	if hasTrailingDigits(c.Username, digits) {
		return nil
	}
	return fmt.Errorf("cannot rotate username: %q must end with %d digits; use %s to keep it fixed, or choose a username and range with matching widths",
		c.Username, digits, fixedHint)
}

func prompt(label string, secret bool) (string, error) {
	fmt.Print(label)
	if secret && term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		return string(b), err
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func cmdOnce(name string, args []string) int {
	fs, cfgFlag, verboseFlag := newFlagSet(name)
	force := fs.Bool("force", name == "login", "log in even if the internet already works")
	dryRun := fs.Bool("dry-run", false, "discover and print the login request without sending credentials")
	portalURL := fs.String("url", "", "use this portal entry URL instead of discovering one")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !finishFlags(fs, cfgFlag, verboseFlag) {
		return 2
	}

	a, err := openApp()
	if err != nil {
		return fail(err)
	}
	defer a.close()

	if _, err := a.once(onceOptions{force: *force, dryRun: *dryRun, url: *portalURL}); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	return 0
}

func (a *app) once(opts onceOptions) (checkOutcome, error) {
	if !opts.dryRun && opts.url == "" {
		// Recover the link before probing. On macOS the watcher is a poller,
		// so this also handles a reassociation that happened between ticks.
		a.maintainNetwork()
	}
	if opts.url != "" {
		ctx, err := parsePortalURL(opts.url, a.cfg.PortalHosts)
		if err != nil {
			return checkOutcome{}, err
		}
		ctx = ctx.withClientMAC(currentClientMAC(a.cfg), time.Now())
		if !opts.force && !opts.dryRun {
			if res := probe(a.cfg, a.cfg.timeout()); res.Online {
				a.log.Printf("already online; nothing to do (use --force to test a login)")
				return checkOutcome{Online: true}, nil
			}
		}
		attempted, err := a.attempt(ctx, opts)
		if err != nil {
			return checkOutcome{Attempted: attempted}, err
		}
		if opts.dryRun {
			return checkOutcome{Attempted: attempted}, nil
		}
		if !attempted {
			return checkOutcome{Skipped: true}, nil
		}
		return checkOutcome{Online: true, Attempted: true, LoggedIn: true}, nil
	}

	res := probe(a.cfg, a.cfg.timeout())
	if res.Online && !opts.dryRun {
		if !opts.force {
			return checkOutcome{Online: true}, nil
		}
		ctx := a.cachedPortal()
		if ctx == nil {
			return checkOutcome{Online: true}, errors.New("already online and no cached portal URL to force a login with")
		}
		attempted, err := a.attempt(ctx, opts)
		if err != nil {
			return checkOutcome{Online: true, Attempted: attempted}, err
		}
		if !attempted {
			return checkOutcome{Online: true, Skipped: true}, nil
		}
		return checkOutcome{Online: true, Attempted: true, LoggedIn: true}, nil
	}

	var ctx *PortalContext
	switch {
	case res.Context != nil:
		ctx = res.Context
	case res.Online:
		fmt.Println("online: yes (nothing to log in to)")
		return checkOutcome{Online: true}, nil
	default:
		// A cached redirect can be answered from the gateway's cache for a
		// previous client MAC. Retry once with a unique query string before
		// falling back to the remembered entry URL.
		fresh := probeFresh(a.cfg, a.cfg.timeout())
		switch {
		case fresh.Context != nil:
			ctx = fresh.Context
			a.log.Printf("found a fresh portal URL after a cache-busted probe")
		case fresh.Online:
			fmt.Println("online: yes (nothing to log in to)")
			return checkOutcome{Online: true}, nil
		default:
			if fresh.Detail != "" {
				res.Detail = fresh.Detail
			}
		}
		if ctx == nil && a.wifiEnabled() && a.ensureWiFi("portal not reachable", true) {
			// The link moved to a target network; give it one fresh probe
			// before falling back to a URL learned on the previous network.
			if again := probe(a.cfg, a.cfg.timeout()); again.Context != nil {
				ctx = again.Context
			} else if again.Online {
				fmt.Println("online: yes (nothing to log in to)")
				return checkOutcome{Online: true}, nil
			}
		}
		if ctx == nil {
			ctx = a.cachedPortal()
			if ctx == nil {
				if res.FoundURL != "" {
					return checkOutcome{}, fmt.Errorf("captive portal found at %s but it is not an allowed Omada entry URL", res.FoundURL)
				}
				if res.Detail != "" {
					return checkOutcome{}, fmt.Errorf("not online and no portal URL: %s", res.Detail)
				}
				return checkOutcome{}, errors.New("not online and no captive portal redirect was found")
			}
			a.log.Printf("no portal redirect parsed; using cached portal URL refreshed for client %s", ctx.ClientMAC)
		}
	}

	attempted, err := a.attempt(ctx, opts)
	if err != nil {
		return checkOutcome{Attempted: attempted}, err
	}
	if opts.dryRun {
		return checkOutcome{Attempted: attempted}, nil
	}
	if !attempted {
		return checkOutcome{Skipped: true}, nil
	}
	return checkOutcome{Online: true, Attempted: true, LoggedIn: true}, nil
}

// cachedPortal returns the freshest remembered entry URL, updated for the
// current client MAC and current timestamp. Omada ties an entry URL to the
// client that received it, and macOS rotates private Wi-Fi addresses, so the
// stored cid is often stale by the time it is needed.
func (a *app) cachedPortal() *PortalContext {
	mac := currentClientMAC(a.cfg)
	current := ""
	if a.wifiEnabled() {
		current = wifiCurrentSSID(wifiInterface(a.cfg))
	}
	for _, raw := range []string{a.state.load().LastPortalURL, a.cfg.PortalURL} {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		ctx, err := parsePortalURL(raw, a.cfg.PortalHosts)
		if err != nil {
			a.log.Printf("cached portal URL rejected: %v", err)
			continue
		}
		// An entry URL carries the ssid/ap it was issued for. Reusing it on a
		// different network would log in against stale details and record the
		// wrong SSID, so wait for a fresh redirect instead.
		if current != "" && ctx.SSID != "" && !sameSSID(current, ctx.SSID) {
			a.log.Printf("cached portal URL is for %q, not the current %q; ignoring it", ctx.SSID, current)
			continue
		}
		return ctx.withClientMAC(mac, time.Now())
	}
	return nil
}

// refreshPortal re-discovers the entry URL after the portal rejects the client
// id, then falls back to the cached URL refreshed for the current MAC.
func (a *app) refreshPortal(fallback *PortalContext) *PortalContext {
	mac := currentClientMAC(a.cfg)
	if res := probeFresh(a.cfg, a.cfg.timeout()); res.Context != nil {
		a.log.Printf("portal: refreshed entry URL for client %s", mac)
		return res.Context.withClientMAC(mac, time.Now())
	}
	if fallback != nil {
		return fallback.withClientMAC(mac, time.Now())
	}
	if ctx := a.cachedPortal(); ctx != nil {
		return ctx
	}
	a.state.clearPortalURL()
	return nil
}

func (a *app) attempt(ctx *PortalContext, opts onceOptions) (bool, error) {
	if !opts.force && !opts.dryRun && a.state.inBackoff() {
		if opts.verbose {
			a.log.Printf("backoff active after %d failures; skipping this attempt", failThreshold)
		}
		return false, nil
	}

	lk, ok, err := acquireLock(a.dir)
	if err != nil {
		return false, fmt.Errorf("lock: %w", err)
	}
	if !ok {
		if opts.verbose {
			a.log.Printf("another instance is running; skipping")
		}
		return false, nil
	}
	defer lk.release()

	// Always log in with the MAC currently on the wire; the ap/ssid fields in
	// a cached URL are still the best information available for this network.
	ctx = ctx.withClientMAC(currentClientMAC(a.cfg), time.Now())

	attempts := a.cfg.loginAttempts()
	if opts.dryRun {
		attempts = 1
	}
	attempted := false
	var lastErr error
	for i := 0; i < attempts; i++ {
		username, err := a.usernames.next(a.cfg)
		if err != nil {
			return attempted, err
		}
		if i > 0 {
			// Give the controller a moment to release the previous attempt.
			time.Sleep(time.Duration(i) * time.Second)
		}
		attempted = true
		err = doLoginAs(a.cfg, ctx, username, opts.dryRun, a.log)
		if err == nil {
			if opts.dryRun {
				return true, nil
			}
			a.state.recordSuccess(ctx.PortalURL, a.ssidForState(ctx))
			return true, nil
		}
		lastErr = err
		if opts.dryRun {
			return true, err
		}
		a.log.Printf("attempt %d/%d failed: %v", i+1, attempts, err)
		if !isRetryableLoginError(err) {
			break
		}
		if shouldRefreshPortal(err) {
			if next := a.refreshPortal(ctx); next != nil {
				ctx = next
			} else {
				break
			}
		}
	}
	if lastErr != nil {
		a.state.recordFailure(lastErr.Error())
	}
	if attempted && !opts.dryRun && isReachabilityError(lastErr) {
		// A dead link is not a credential problem; try to bring Wi-Fi back
		// before the next check instead of waiting for the full backoff.
		a.ensureWiFi("portal unreachable", true)
	}
	return attempted, lastErr
}

// ssidForState prefers the SSID the portal reported, falling back to the
// network the OS says we are on when it can be read.
func (a *app) ssidForState(ctx *PortalContext) string {
	if ctx != nil && strings.TrimSpace(ctx.SSID) != "" {
		return strings.TrimSpace(ctx.SSID)
	}
	if !a.wifiEnabled() {
		return ""
	}
	return wifiCurrentSSID(wifiInterface(a.cfg))
}

func cmdRun(args []string) int {
	fs, cfgFlag, verboseFlag := newFlagSet("run")
	interval := fs.Int("interval", 0, "online check interval in seconds (overrides config)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !finishFlags(fs, cfgFlag, verboseFlag) {
		return 2
	}

	a, err := openApp()
	if err != nil {
		return fail(err)
	}
	defer a.close()
	if *interval > 0 {
		a.cfg.IntervalSeconds = *interval
	}
	if err := a.cfg.validate(); err != nil {
		return fail(err)
	}

	// On Linux this wakes immediately when NetworkManager changes the link or
	// an address. macOS and Windows poll a cheap fingerprint every 2 seconds.
	// Other platforms fall back to the normal interval.
	wake := make(chan struct{}, 1)
	stopWatch := watchNetwork(wake)
	defer stopWatch()

	a.log.Printf("starting daemon: online=%ds retry=%ds..%ds portal_hosts=%v",
		a.cfg.IntervalSeconds, a.cfg.RetryMinSeconds, a.cfg.RetryMaxSeconds, a.cfg.PortalHosts)
	if desc := a.cfg.UsernameRotation.description(); desc != "" {
		a.log.Printf("username rotation enabled: %s", desc)
	}
	fmt.Printf("%s running (online check every %ds, instant on network change)\n", appName, a.cfg.IntervalSeconds)

	sig := make(chan os.Signal, 1)
	reload := reloadSignal()
	notify := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if reload != nil {
		notify = append(notify, reload)
	}
	signal.Notify(sig, notify...)
	defer signal.Stop(sig)

	retry := a.cfg.retryMin()
	for {
		out, runErr := a.once(onceOptions{})
		if runErr != nil {
			// The service runs without --verbose, so a silent probe failure
			// looks like a daemon that does nothing. Log each distinct error
			// once instead of repeating it on every retry.
			if runErr.Error() != a.lastCheckErr {
				a.log.Printf("check failed: %v", runErr)
				a.lastCheckErr = runErr.Error()
			}
			if verbose {
				fmt.Fprintln(os.Stderr, "error:", runErr)
			}
		} else {
			a.lastCheckErr = ""
		}
		if a.netChanged {
			// A real link/address/route transition should retry quickly even
			// if the first check after it fails. Scan-only wakes leave the
			// fingerprint unchanged and must not reset the backoff.
			retry = a.cfg.retryMin()
			a.netChanged = false
		}
		delay, next := a.nextDelay(out, runErr, retry)
		retry = next

		timer := time.NewTimer(delay)
	wait:
		for {
			select {
			case <-timer.C:
				break wait
			case <-wake:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				a.log.Printf("network watcher wake; checking now")
				break wait
			case s := <-sig:
				if reload != nil && s == reload {
					if err := a.reload(*interval); err != nil {
						a.log.Printf("reload failed: %v", err)
					} else {
						a.log.Printf("config reloaded: online=%ds retry=%ds..%ds",
							a.cfg.IntervalSeconds, a.cfg.RetryMinSeconds, a.cfg.RetryMaxSeconds)
					}
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					retry = a.cfg.retryMin()
					break wait
				}
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				a.log.Printf("stopping on %s", s)
				return 0
			}
		}
		timer.Stop()
	}
}

// nextDelay implements the daemon's adaptive schedule: sleep for the normal
// interval while healthy, and back off exponentially while the portal is
// refusing or the network is down.
func (a *app) nextDelay(out checkOutcome, err error, retry time.Duration) (time.Duration, time.Duration) {
	if out.Online && err == nil {
		return a.cfg.interval(), a.cfg.retryMin()
	}
	if retry < a.cfg.retryMin() {
		retry = a.cfg.retryMin()
	}
	delay := retry
	next := retry * 2
	if next > a.cfg.retryMax() {
		next = a.cfg.retryMax()
	}
	return delay, next
}

func (a *app) reload(intervalOverride int) error {
	cfg, err := loadConfig(a.cfgPath)
	if err != nil {
		return err
	}
	if intervalOverride > 0 {
		cfg.IntervalSeconds = intervalOverride
	}
	a.cfg = cfg
	a.usernames.reset()
	return nil
}

type statusReport struct {
	Online           bool   `json:"online"`
	PortalURL        string `json:"portal_url,omitempty"`
	Username         string `json:"username"`
	UsernameRotation string `json:"username_rotation,omitempty"`
	ConfigPath       string `json:"config_path"`
	StatePath        string `json:"state_path"`
	LogPath          string `json:"log_path"`
	FailCount        int    `json:"fail_count"`
	LastError        string `json:"last_error,omitempty"`
	SSID             string `json:"ssid,omitempty"`
	Interface        string `json:"interface,omitempty"`
	IPv4             string `json:"ipv4,omitempty"`
	Gateway          string `json:"gateway,omitempty"`
	MAC              string `json:"mac,omitempty"`
	WiFiEnabled      bool   `json:"wifi_enabled"`
	LastSSID         string `json:"last_ssid,omitempty"`
}

func cmdStatus(args []string) int {
	fs, cfgFlag, verboseFlag := newFlagSet("status")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !finishFlags(fs, cfgFlag, verboseFlag) {
		return 2
	}

	a, err := openApp()
	if err != nil {
		return fail(err)
	}
	defer a.close()

	res := probe(a.cfg, a.cfg.timeout())
	st := a.state.load()
	net := currentWiFiStatusWithSSID(a.cfg)
	report := statusReport{
		Online:           res.Online,
		Username:         a.cfg.Username,
		UsernameRotation: a.cfg.UsernameRotation.description(),
		ConfigPath:       a.cfgPath,
		StatePath:        a.state.path(),
		LogPath:          a.log.Path(),
		FailCount:        st.FailCount,
		LastError:        st.LastError,
		SSID:             net.SSID,
		Interface:        net.Interface,
		IPv4:             net.IPv4,
		Gateway:          net.Gateway,
		MAC:              net.MAC,
		WiFiEnabled:      a.wifiEnabled(),
		LastSSID:         st.LastSSID,
	}
	if res.Context != nil {
		report.PortalURL = res.Context.PortalURL
	} else if res.FoundURL != "" {
		report.PortalURL = res.FoundURL
	} else if ctx := a.cachedPortal(); ctx != nil {
		report.PortalURL = ctx.PortalURL
	}

	if *asJSON {
		data, _ := marshalIndent(report)
		fmt.Print(string(data))
		return 0
	}
	if report.Online {
		fmt.Println("online: yes")
	} else {
		fmt.Println("online: no")
	}
	if report.PortalURL != "" {
		fmt.Printf("portal: %s\n", report.PortalURL)
	} else {
		fmt.Println("portal: not found")
	}
	if report.SSID != "" || report.Interface != "" {
		fmt.Printf("wifi:   %s (%s)\n", orUnknown(report.SSID), orUnknown(report.Interface))
	}
	if report.WiFiEnabled {
		fmt.Println("recover: on")
	}
	user := report.Username
	if user == "" {
		user = "(generated)"
	}
	fmt.Printf("user:   %s\n", user)
	if report.UsernameRotation != "" {
		fmt.Printf("rotate: %s\n", report.UsernameRotation)
	}
	fmt.Printf("config: %s\n", report.ConfigPath)
	fmt.Printf("log:    %s\n", report.LogPath)
	if st.FailCount > 0 {
		fmt.Printf("fails:  %d (last: %s)\n", st.FailCount, st.LastError)
	}
	return 0
}

func cmdDiscover(args []string) int {
	fs, cfgFlag, verboseFlag := newFlagSet("discover")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !finishFlags(fs, cfgFlag, verboseFlag) {
		return 2
	}

	a, err := openApp()
	if err != nil {
		return fail(err)
	}
	defer a.close()

	res := probe(a.cfg, a.cfg.timeout())
	switch {
	case res.Context != nil:
		fmt.Println(res.Context.PortalURL)
		return 0
	case res.FoundURL != "":
		fmt.Println(res.FoundURL)
		return 0
	case res.Online:
		fmt.Fprintln(os.Stderr, "online: no captive portal")
		return 1
	}
	if ctx := a.cachedPortal(); ctx != nil {
		fmt.Println(ctx.PortalURL)
		return 0
	}
	fmt.Fprintln(os.Stderr, "no portal URL found")
	return 1
}

func cmdRandomize(args []string) int {
	fs, cfgFlag, verboseFlag := newFlagSet("randomize")
	rangeFlag := fs.String("range", "", "suffix range to rotate through (default 001-112)")
	off := fs.Bool("off", false, "disable username suffix rotation")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !finishFlags(fs, cfgFlag, verboseFlag) {
		return 2
	}

	if *off && strings.TrimSpace(*rangeFlag) != "" {
		fmt.Fprintln(os.Stderr, "use either --range or --off, not both")
		return 2
	}

	a, err := openApp()
	if err != nil {
		return fail(err)
	}
	defer a.close()

	if *off {
		if strings.TrimSpace(a.cfg.Username) == "" {
			return fail(errors.New("randomize --off needs a fixed username; create one with: init --fixed --username NAME"))
		}
		a.cfg.UsernameRotation = nil
		if err := saveConfig(a.cfgPath, a.cfg); err != nil {
			return fail(err)
		}
		fmt.Printf("username rotation disabled; using %s\n", a.cfg.Username)
	} else {
		raw := strings.TrimSpace(*rangeFlag)
		if raw == "" {
			raw = fmt.Sprintf("%0*d-%0*d", defaultSuffixDigits, 1, defaultSuffixDigits, defaultSuffixMax)
		}
		digits, min, max, err := parseSuffixRange(raw)
		if err != nil {
			return fail(err)
		}
		a.cfg.UsernameRotation = &UsernameRotation{
			Enabled:    true,
			Digits:     digits,
			Min:        min,
			Max:        max,
			SuffixOnly: strings.TrimSpace(a.cfg.Username) == "",
		}
		if err := checkRotationUsername(a.cfg, "--off"); err != nil {
			return fail(err)
		}
		if err := saveConfig(a.cfgPath, a.cfg); err != nil {
			return fail(err)
		}
		prefix := ""
		if a.cfg.Username != "" {
			prefix = a.cfg.Username[:len(a.cfg.Username)-digits]
		}
		fmt.Printf("username rotation: %s\n", a.cfg.UsernameRotation.description())
		fmt.Printf("usernames:         %s%0*d ... %s%0*d\n",
			prefix, digits, min, prefix, digits, max)
	}
	fmt.Printf("saved %s\n", a.cfgPath)
	fmt.Println("reload or restart the daemon to apply it")
	return 0
}

func cmdInstall(args []string) int {
	fs, cfgFlag, verboseFlag := newFlagSet("install")
	interval := fs.Int("interval", 0, "seconds between checks (overrides config)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !finishFlags(fs, cfgFlag, verboseFlag) {
		return 2
	}

	a, err := openApp()
	if err != nil {
		return fail(err)
	}
	defer a.close()
	if *interval > 0 {
		// Persist the override so the installed daemon and `status` agree,
		// and so later edits plus SIGHUP actually take effect.
		a.cfg.IntervalSeconds = *interval
		if err := saveConfig(a.cfgPath, a.cfg); err != nil {
			return fail(err)
		}
	}
	if err := a.cfg.validate(); err != nil {
		return fail(err)
	}
	exe, err := os.Executable()
	if err != nil {
		return fail(fmt.Errorf("locate executable: %w", err))
	}
	exe, _ = filepath.EvalSymlinks(exe)

	spec := serviceSpec{
		Executable:  exe,
		ConfigPath:  a.cfgPath,
		Interval:    a.cfg.interval(),
		LogPath:     filepath.Join(a.dir, "service.log"),
		DefaultLog:  filepath.Join(a.dir, appName+".log"),
		Description: "Omada captive-portal auto-login",
	}
	if err := installService(spec); err != nil {
		return fail(err)
	}
	fmt.Printf("installed %s service\n", appName)
	fmt.Printf("  executable: %s\n", exe)
	fmt.Printf("  config:     %s\n", a.cfgPath)
	fmt.Printf("  mode:       daemon with restart-on-failure\n")
	fmt.Printf("  checks:     every %s online, %s..%s while offline\n",
		spec.Interval, a.cfg.retryMin(), a.cfg.retryMax())
	fmt.Printf("  log:        %s\n", spec.DefaultLog)
	for _, note := range platformNotes() {
		fmt.Printf("  note:       %s\n", note)
	}
	return 0
}

// platformNotes adds distro/desktop hints without changing service behaviour.
func platformNotes() []string {
	var notes []string
	if runtime.GOOS != "linux" {
		return notes
	}
	if data, err := os.ReadFile("/etc/os-release"); err == nil {
		osr := strings.ToLower(string(data))
		if strings.Contains(osr, "id=cachyos") || strings.Contains(osr, "id=arch") {
			notes = append(notes, "Arch/CachyOS detected: static binary, no runtime packages needed")
		}
	}
	if os.Getenv("HYPRLAND_INSTANCE_SIGNATURE") != "" ||
		strings.Contains(strings.ToLower(os.Getenv("XDG_CURRENT_DESKTOP")), "hyprland") {
		notes = append(notes, "Hyprland detected: the systemd user service follows your session")
	}
	notes = append(notes, "link/address changes are handled immediately via netlink")
	return notes
}

func cmdUninstall(args []string) int {
	fs, cfgFlag, verboseFlag := newFlagSet("uninstall")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !finishFlags(fs, cfgFlag, verboseFlag) {
		return 2
	}

	if err := uninstallService(); err != nil {
		return fail(err)
	}
	fmt.Printf("removed %s service\n", appName)
	return 0
}

func fail(err error) int {
	fmt.Fprintln(os.Stderr, "error:", err)
	return 1
}
