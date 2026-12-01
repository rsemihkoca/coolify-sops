// coolify-sops makes a Coolify application's environment variables match the
// dotenv files declared in a manifest, decrypting SOPS files on the fly.
// It never prints values, only key names.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

const driftExitCode = 2

// version is set at build time: -ldflags "-X main.version=v1.2.3".
var version = "dev"

type manifest struct {
	Version      int                    `yaml:"version"`
	Environments map[string]environment `yaml:"environments"`
}

type environment struct {
	CoolifyProfile string                 `yaml:"coolify_profile"`
	Applications   map[string]application `yaml:"applications"`
}

type application struct {
	UUID                  string   `yaml:"uuid"`
	Ownership             string   `yaml:"ownership"`
	Sources               []source `yaml:"sources"`
	PlatformOwnedKeys     []string `yaml:"platform_owned_keys"`
	PlatformOwnedPrefixes []string `yaml:"platform_owned_prefixes"`
}

type source struct {
	Path string `yaml:"path"`
}

type envRow struct {
	UUID  string `json:"uuid"`
	Key   string `json:"key"`
	Value string `json:"value"`
}

type changeSet struct {
	New      []string
	Changed  []string
	Same     []string
	Extra    []envRow
	External []string
}

type appState struct {
	Name    string
	Config  application
	Desired map[string]string
	Actual  map[string]envRow
	Changes changeSet
}

func main() {
	if len(os.Args) < 2 {
		usage(os.Stderr)
		os.Exit(1)
	}

	command := os.Args[1]
	switch command {
	case "version", "--version", "-v":
		fmt.Println(version)
		return
	case "help", "--help", "-h":
		usage(os.Stdout)
		return
	}
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	manifestPath := fs.String("manifest", "manifest.yaml", "path to the manifest")
	appFilter := fs.String("app", "", "only reconcile one named application")
	force := fs.Bool("force", false, "delete unmanaged Coolify keys during apply")
	if err := fs.Parse(normalizeArgs(os.Args[2:])); err != nil {
		os.Exit(1)
	}
	configureSOPSKey()

	switch command {
	case "init":
		if err := initCommand(*manifestPath); err != nil {
			fatal(err)
		}
	case "plan", "apply":
		if fs.NArg() != 1 {
			usage(os.Stderr)
			os.Exit(1)
		}
		m, root, err := loadManifest(*manifestPath)
		if err != nil {
			fatal(err)
		}
		env, ok := m.Environments[fs.Arg(0)]
		if !ok {
			fatal(fmt.Errorf("unknown environment %q", fs.Arg(0)))
		}
		states, err := inspect(root, env, *appFilter)
		if err != nil {
			fatal(err)
		}
		drift := printPlan(fs.Arg(0), states)
		if command == "apply" {
			if hasUnmanagedExtras(states) && !*force {
				fatal(errors.New("unmanaged Coolify keys found; add each to a source file or to platform_owned_keys, or re-run with --force to delete them"))
			}
			if err := apply(root, env.CoolifyProfile, states); err != nil {
				fatal(err)
			}
			fmt.Println("✓ reconciliation applied; deploy separately to roll values into containers")
			return
		}
		if drift {
			os.Exit(driftExitCode)
		}
	default:
		usage(os.Stderr)
		os.Exit(1)
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `usage: coolify-sops <command> [environment] [flags]

commands:
  init                 check coolify/sops, Coolify contexts and every source file
  plan  <environment>  show which keys differ (exit 0 = in sync, 2 = drift)
  apply <environment>  push the manifest's env to Coolify (does not redeploy)
  version

flags:
  --manifest path   manifest file (default manifest.yaml)
  --app name        only this application
  --force           apply: also delete Coolify keys the manifest does not declare
`)
}

// The standard flag package stops parsing at the first positional argument.
// Operators naturally write `check production --app gateway`, so normalize
// supported flags before delegating to it.
func normalizeArgs(args []string) []string {
	flags := make([]string, 0, len(args))
	positionals := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--app" || arg == "--manifest" {
			flags = append(flags, arg)
			if i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		if strings.HasPrefix(arg, "-") {
			flags = append(flags, arg)
			continue
		}
		positionals = append(positionals, arg)
	}
	return append(flags, positionals...)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "coolify-sops:", err)
	os.Exit(1)
}

// configureSOPSKey points sops at ~/.config/sops/age/keys.txt when the caller
// has not chosen a key source. sops' own default differs on macOS
// (~/Library/Application Support), so the same path works on both systems.
// SOPS_AGE_KEY and SOPS_AGE_KEY_CMD (e.g. a password manager) are left alone.
func configureSOPSKey() {
	for _, name := range []string{"SOPS_AGE_KEY_FILE", "SOPS_AGE_KEY", "SOPS_AGE_KEY_CMD"} {
		if os.Getenv(name) != "" {
			return
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	keyPath := filepath.Join(home, ".config", "sops", "age", "keys.txt")
	if _, err := os.Stat(keyPath); err == nil {
		_ = os.Setenv("SOPS_AGE_KEY_FILE", keyPath)
	}
}

func initCommand(manifestPath string) error {
	if _, err := exec.LookPath("coolify"); err != nil {
		return errors.New("coolify CLI is required")
	}
	if _, err := exec.LookPath("sops"); err != nil {
		return errors.New("sops is required")
	}
	m, root, err := loadManifest(manifestPath)
	if err != nil {
		return err
	}
	fmt.Println("1/4 prerequisites: coolify and sops available")
	profiles, err := commandOutput("coolify", "context", "list", "--format", "json")
	if err != nil {
		return fmt.Errorf("list Coolify profiles: %w", err)
	}
	var known []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(profiles, &known); err != nil {
		return fmt.Errorf("parse Coolify profiles: %w", err)
	}
	available := map[string]bool{}
	for _, profile := range known {
		available[profile.Name] = true
	}
	fmt.Println("2/4 Coolify profiles discovered")
	for name, env := range m.Environments {
		if !available[env.CoolifyProfile] {
			return fmt.Errorf("environment %q needs missing Coolify profile %q", name, env.CoolifyProfile)
		}
		if _, err := commandOutput("coolify", "--context", env.CoolifyProfile, "app", "list", "--format", "json"); err != nil {
			return fmt.Errorf("verify Coolify profile %q: %w", env.CoolifyProfile, err)
		}
	}
	fmt.Println("3/4 declared Coolify profiles reachable")
	for envName, env := range m.Environments {
		if _, err := inspectDesired(root, env, ""); err != nil {
			return fmt.Errorf("validate desired env for %s: %w", envName, err)
		}
	}
	fmt.Println("4/4 manifest sources and SOPS decryption verified")
	fmt.Println("✓ ready; next: coolify-sops plan <environment>")
	return nil
}

func loadManifest(path string) (manifest, string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return manifest{}, "", err
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return manifest{}, "", err
	}
	var m manifest
	if err := yaml.Unmarshal(b, &m); err != nil {
		return manifest{}, "", fmt.Errorf("parse manifest: %w", err)
	}
	if m.Version != 1 || len(m.Environments) == 0 {
		return manifest{}, "", errors.New("manifest must contain version: 1 and environments")
	}
	for name, env := range m.Environments {
		if env.CoolifyProfile == "" || len(env.Applications) == 0 {
			return manifest{}, "", fmt.Errorf("environment %q must have coolify_profile and applications", name)
		}
		for appName, app := range env.Applications {
			if app.UUID == "" || len(app.Sources) == 0 {
				return manifest{}, "", fmt.Errorf("application %s/%s needs uuid and sources", name, appName)
			}
			if app.Ownership != "" && app.Ownership != "exact" {
				return manifest{}, "", fmt.Errorf("application %s/%s: ownership must be exact (the only supported mode)", name, appName)
			}
		}
	}
	return m, filepath.Dir(abs), nil
}

func inspect(root string, env environment, appFilter string) ([]appState, error) {
	desired, err := inspectDesired(root, env, appFilter)
	if err != nil {
		return nil, err
	}
	states := make([]appState, 0, len(desired))
	for _, state := range desired {
		actual, err := coolifyEnv(env.CoolifyProfile, state.Config.UUID)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", state.Name, err)
		}
		state.Actual = actual
		state.Changes = compare(state.Desired, actual, state.Config.PlatformOwnedKeys, state.Config.PlatformOwnedPrefixes)
		states = append(states, state)
	}
	return states, nil
}

func inspectDesired(root string, env environment, appFilter string) ([]appState, error) {
	if appFilter != "" {
		if _, ok := env.Applications[appFilter]; !ok {
			return nil, fmt.Errorf("unknown application %q", appFilter)
		}
	}
	names := make([]string, 0, len(env.Applications))
	for name := range env.Applications {
		if appFilter == "" || name == appFilter {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	states := make([]appState, 0, len(names))
	for _, name := range names {
		app := env.Applications[name]
		desired := map[string]string{}
		for _, src := range app.Sources {
			if src.Path == "" {
				return nil, fmt.Errorf("%s has a source without path", name)
			}
			contents, err := readSource(filepath.Join(root, src.Path))
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", src.Path, err)
			}
			values, err := parseDotenv(contents)
			if err != nil {
				return nil, fmt.Errorf("parse %s: %w", src.Path, err)
			}
			for key, value := range values {
				desired[key] = value
			}
		}
		for key := range desired {
			if isPlatformOwned(key, app.PlatformOwnedKeys, app.PlatformOwnedPrefixes) {
				delete(desired, key)
			}
		}
		states = append(states, appState{Name: name, Config: app, Desired: desired})
	}
	return states, nil
}

func readSource(path string) ([]byte, error) {
	if !isSOPSSecretFile(path) {
		return os.ReadFile(path)
	}
	return commandOutput("sops", "-d", "--input-type", "dotenv", "--output-type", "dotenv", path)
}

func isSOPSSecretFile(path string) bool {
	base := filepath.Base(path)
	return strings.HasPrefix(base, "secrets") && strings.HasSuffix(base, ".env")
}

func parseDotenv(contents []byte) (map[string]string, error) {
	values := map[string]string{}
	for lineNumber, raw := range strings.Split(string(contents), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
			return nil, fmt.Errorf("line %d is not KEY=VALUE", lineNumber+1)
		}
		values[strings.TrimSpace(parts[0])] = parts[1]
	}
	return values, nil
}

func coolifyEnv(profile, uuid string) (map[string]envRow, error) {
	b, err := commandOutput("coolify", "--context", profile, "app", "env", "list", uuid, "--show-sensitive", "--format", "json")
	if err != nil {
		return nil, err
	}
	var rows []envRow
	if err := json.Unmarshal(b, &rows); err != nil {
		return nil, fmt.Errorf("parse Coolify env response: %w", err)
	}
	actual := make(map[string]envRow, len(rows))
	for _, row := range rows {
		if row.Key != "" {
			actual[row.Key] = row
		}
	}
	return actual, nil
}

func compare(desired map[string]string, actual map[string]envRow, externalKeys, externalPrefixes []string) changeSet {
	changes := changeSet{}
	for key, value := range desired {
		row, exists := actual[key]
		switch {
		case !exists:
			changes.New = append(changes.New, key)
		case row.Value != value:
			changes.Changed = append(changes.Changed, key)
		default:
			changes.Same = append(changes.Same, key)
		}
	}
	for key, row := range actual {
		if _, managed := desired[key]; managed {
			continue
		}
		if isPlatformOwned(key, externalKeys, externalPrefixes) {
			changes.External = append(changes.External, key)
			continue
		}
		changes.Extra = append(changes.Extra, row)
	}
	sort.Strings(changes.New)
	sort.Strings(changes.Changed)
	sort.Strings(changes.Same)
	sort.Strings(changes.External)
	sort.Slice(changes.Extra, func(i, j int) bool { return changes.Extra[i].Key < changes.Extra[j].Key })
	return changes
}

func isPlatformOwned(key string, platformOwnedKeys, platformOwnedPrefixes []string) bool {
	for _, candidate := range platformOwnedKeys {
		if key == candidate {
			return true
		}
	}
	for _, prefix := range platformOwnedPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func printPlan(environment string, states []appState) bool {
	drift := false
	for _, state := range states {
		c := state.Changes
		fmt.Printf("── %s/%s ──\n", environment, state.Name)
		for _, key := range c.New {
			fmt.Printf("  + NEW      %s\n", key)
		}
		for _, key := range c.Changed {
			fmt.Printf("  ~ CHANGED  %s\n", key)
		}
		for _, row := range c.Extra {
			fmt.Printf("  - EXTRA    %s\n", row.Key)
		}
		for _, key := range c.External {
			fmt.Printf("    external %s\n", key)
		}
		fmt.Printf("  summary: %d new, %d changed, %d same, %d extra, %d external\n", len(c.New), len(c.Changed), len(c.Same), len(c.Extra), len(c.External))
		if len(c.New)+len(c.Changed)+len(c.Extra) > 0 {
			drift = true
		}
	}
	return drift
}

func apply(root, profile string, states []appState) error {
	for _, state := range states {
		path, err := writeTemporaryDotenv(root, state.Desired)
		if err != nil {
			return err
		}
		_, syncErr := commandOutput("coolify", "--context", profile, "app", "env", "sync", state.Config.UUID, "--file", path)
		removeErr := removeTemporary(path)
		if syncErr != nil {
			return fmt.Errorf("sync %s: %w", state.Name, syncErr)
		}
		if removeErr != nil {
			return removeErr
		}
		for _, row := range state.Changes.Extra {
			if row.UUID == "" {
				return fmt.Errorf("cannot delete %s/%s: Coolify returned no env UUID", state.Name, row.Key)
			}
			if _, err := commandOutput("coolify", "--context", profile, "app", "env", "delete", state.Config.UUID, row.UUID, "--force"); err != nil {
				return fmt.Errorf("delete %s/%s: %w", state.Name, row.Key, err)
			}
		}
	}
	return nil
}

func hasUnmanagedExtras(states []appState) bool {
	for _, state := range states {
		if len(state.Changes.Extra) > 0 {
			return true
		}
	}
	return false
}

func writeTemporaryDotenv(root string, desired map[string]string) (string, error) {
	f, err := os.CreateTemp(root, ".coolify-sops-*")
	if err != nil {
		return "", err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", err
	}
	keys := make([]string, 0, len(desired))
	for key := range desired {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if _, err := fmt.Fprintf(f, "%s=%s\n", key, desired[key]); err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
			return "", err
		}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func removeTemporary(path string) error {
	contents, err := os.ReadFile(path)
	if err == nil {
		_ = os.WriteFile(path, bytes.Repeat([]byte{0}, len(contents)), 0o600)
	}
	return os.Remove(path)
}

func commandOutput(name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	cmd.Env = os.Environ()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout, nil
}
