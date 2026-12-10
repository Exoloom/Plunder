// Package reload applies changes to people while Plunder runs.
//
// A running container's environment never changes, so Plunder reads its own service from the
// compose file instead: the folder holding it is mounted read-only at /config. When the file is
// saved, USERS, ADMIN_TOKEN and TOKEN apply within seconds. Every other setting applies the usual
// way, when `docker compose up -d` recreates the container. Without the mount, everything does.
package reload

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Dir is where the folder holding the compose file is mounted.
const Dir = "/config"

// Result is what applying a change did.
type Result struct {
	Added   []string
	Removed []string
	// People whose token changed: their old addon URL stopped working.
	NewToken          []string
	AdminTokenChanged bool
	StreamsEnded      int
}

// Changed reports whether anything changed.
func (r Result) Changed() bool {
	return len(r.Added)+len(r.Removed)+len(r.NewToken) > 0 || r.AdminTokenChanged
}

// standardNames are the names `docker compose` looks for, in its order.
var standardNames = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}

// Read returns the environment of Plunder's service in the compose file in dir, and the file's
// name. env is nil when dir holds no compose file, which means the folder isn't mounted.
func Read(dir string) (env map[string]string, file string, err error) {
	paths, _ := filepath.Glob(filepath.Join(dir, "*.y*ml"))
	type found struct {
		name string
		env  map[string]string
	}
	var matches []found
	var firstErr error
	for _, path := range paths {
		if ext := filepath.Ext(path); ext != ".yml" && ext != ".yaml" {
			continue
		}
		env, err := readFile(path)
		switch {
		case err != nil:
			// Only matters if no file defines Plunder: other YAML may live in the folder too.
			firstErr = cmp.Or(firstErr, fmt.Errorf("%s: %w", filepath.Base(path), err))
		case env != nil:
			matches = append(matches, found{filepath.Base(path), env})
		}
	}
	switch {
	case len(matches) == 1:
		return matches[0].env, matches[0].name, nil
	case len(matches) > 1:
		for _, name := range standardNames {
			if i := slices.IndexFunc(matches, func(f found) bool { return f.name == name }); i >= 0 {
				return matches[i].env, name, nil
			}
		}
		names := make([]string, len(matches))
		for i, m := range matches {
			names[i] = m.name
		}
		return nil, "", fmt.Errorf("Plunder is in several compose files (%s): name yours docker-compose.yml", strings.Join(names, ", "))
	case firstErr != nil:
		return nil, "", firstErr
	case len(paths) > 0:
		return nil, "", errors.New("no compose file in the mounted folder has a plunder service")
	}
	return nil, "", nil
}

// readFile returns the environment of the Plunder service in path, or nil if it has none.
func readFile(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Services map[string]struct {
			Image       string    `yaml:"image"`
			Environment yaml.Node `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		// yaml.v3 errors quote the offending line, which could hold a token.
		return nil, errors.New("isn't valid YAML")
	}
	// The service named plunder, or else the only one running Plunder's image.
	name := ""
	if _, ok := doc.Services["plunder"]; ok {
		name = "plunder"
	} else {
		for n, s := range doc.Services {
			if strings.Contains(s.Image, "plunder") {
				if name != "" {
					return nil, errors.New("has several Plunder services: name yours plunder")
				}
				name = n
			}
		}
	}
	if name == "" {
		return nil, nil
	}

	env := map[string]string{}
	switch node := doc.Services[name].Environment; node.Kind {
	case 0:
	case yaml.MappingNode:
		// Decoded as text, so a setting like SEED_RATIO: 1.50 reads exactly as Docker passes it.
		if err := node.Decode(&env); err != nil {
			return nil, errors.New("environment isn't a list of settings")
		}
	case yaml.SequenceNode:
		var list []string
		if err := node.Decode(&list); err != nil {
			return nil, errors.New("environment isn't a list of settings")
		}
		for _, item := range list {
			k, v, _ := strings.Cut(item, "=")
			env[k] = v
		}
	default:
		return nil, errors.New("environment isn't a list of settings")
	}
	return env, nil
}

// Watch reads the compose file in dir every interval and calls changed when the environment
// found there, or the error reading it, is different from last time. The first read is the
// baseline: Plunder reads the file at startup too.
func Watch(ctx context.Context, dir string, interval time.Duration, log *slog.Logger,
	changed func(env map[string]string, file string, err error)) {
	prevEnv, _, prevErr := Read(dir)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		env, file, err := Read(dir)
		if maps.Equal(env, prevEnv) && errString(err) == errString(prevErr) {
			continue
		}
		// An editor may be halfway through saving: act once two reads agree.
		time.Sleep(interval / 4)
		if again, _, againErr := Read(dir); !maps.Equal(env, again) || errString(err) != errString(againErr) {
			continue
		}
		prevEnv, prevErr = env, err
		log.Debug("compose file changed", "file", file)
		changed(env, file, err)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
