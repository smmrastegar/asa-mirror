package main

// Systems: projects that are not factory sites (docker compose stacks, plain
// containers). They are captured from the running containers themselves, so the
// mirror runs exactly what runs on the server: same image, environment, command,
// user and folders. mirror.json next to the project's key says which containers.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Recipe is <key dir>/mirror.json on the server.
type Recipe struct {
	Kind       string   `json:"kind"` // "system"; empty for a factory site (only telegram is read then)
	Containers []string `json:"containers"`
	Entry      struct {
		Container string `json:"container"`
		Port      int    `json:"port"`
		Health    string `json:"health"`
	} `json:"entry"`
	Domains  []string    `json:"domains"`
	Routes   []RouteSpec `json:"routes,omitempty"` // other domains to other containers (an API on its own domain)
	Empty    []string    `json:"empty"`            // mount targets that start empty on the mirror (logs, caches)
	Pause    []string    `json:"pause"`            // containers frozen for the moment their folders are copied (SQLite)
	Telegram *TGConf     `json:"telegram,omitempty"`
}

type RouteSpec struct {
	Domain    string `json:"domain"`
	Container string `json:"container"`
	Port      int    `json:"port"`
}

type TGConf struct {
	WebhookPath string `json:"webhookPath"`
	SecretEnv   string `json:"secretEnv,omitempty"`
}

type MountSpec struct {
	Target string `json:"target"`
	Path   string `json:"path,omitempty"` // in the payload
	File   bool   `json:"file,omitempty"`
	RO     bool   `json:"ro,omitempty"`
	Empty  bool   `json:"empty,omitempty"`
}

type ContainerSpec struct {
	Name       string      `json:"name"`
	Service    string      `json:"service,omitempty"`
	Image      string      `json:"image"`
	Env        []string    `json:"env"`
	Entrypoint []string    `json:"entrypoint"`
	Cmd        []string    `json:"cmd"`
	WorkingDir string      `json:"workingDir,omitempty"`
	User       string      `json:"user,omitempty"`
	Mounts     []MountSpec `json:"mounts"`
}

func readRecipe(dir string) (*Recipe, error) {
	r := &Recipe{}
	b, err := os.ReadFile(filepath.Join(dir, "mirror.json"))
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	return r, json.Unmarshal(b, r)
}

func readSpecs(dir string) ([]ContainerSpec, error) {
	b, err := os.ReadFile(filepath.Join(dir, "config", "containers.json"))
	if err != nil {
		return nil, err
	}
	var s []ContainerSpec
	return s, json.Unmarshal(b, &s)
}

func has(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

type inspected struct {
	Image  string
	Config struct {
		Env        []string
		Cmd        []string
		Entrypoint []string
		WorkingDir string
		User       string
		Labels     map[string]string
	}
	Mounts []struct {
		Type, Source, Destination string
		RW                        bool
	}
}

func packSystem(name, K string, r *Recipe, base Manifest, items *[]item) (*Manifest, func(), error) {
	m := base
	m.Kind, m.Entry, m.Domains, m.Port, m.HealthPath, m.Telegram, m.Routes = "system", r.Entry.Container, r.Domains, r.Entry.Port, r.Entry.Health, r.Telegram, r.Routes
	for _, rt := range r.Routes {
		if !has(r.Containers, rt.Container) || rt.Port == 0 || rt.Domain == "" {
			return nil, nil, fmt.Errorf("mirror.json: route %q needs one of containers and a port", rt.Domain)
		}
	}
	if !has(r.Containers, r.Entry.Container) || r.Entry.Port == 0 {
		return nil, nil, errors.New("mirror.json: entry.container must be one of containers, with entry.port")
	}
	snap := filepath.Join(K, ".snap")
	os.RemoveAll(snap)
	var refs []string
	cleanup := func() {
		os.RemoveAll(snap)
		for _, ref := range refs {
			run("docker", "rmi", ref)
		}
	}
	var specs []ContainerSpec
	for _, c := range r.Containers {
		out, err := run("docker", "inspect", c)
		if err != nil {
			cleanup()
			return nil, nil, err
		}
		var ins []inspected
		if err := json.Unmarshal([]byte(out), &ins); err != nil || len(ins) != 1 {
			cleanup()
			return nil, nil, fmt.Errorf("inspect %s: %v", c, err)
		}
		in := ins[0]
		ref := strings.ToLower(fmt.Sprintf("asamirror/%s-%s:%s", name, c, m.Day))
		if _, err := run("docker", "tag", in.Image, ref); err != nil {
			cleanup()
			return nil, nil, err
		}
		refs = append(refs, ref)
		s := ContainerSpec{Name: c, Service: in.Config.Labels["com.docker.compose.service"], Image: ref, Env: in.Config.Env,
			Entrypoint: in.Config.Entrypoint, Cmd: in.Config.Cmd, WorkingDir: in.Config.WorkingDir, User: in.Config.User}
		paused := has(r.Pause, c)
		if paused {
			if _, err := run("docker", "pause", c); err != nil {
				cleanup()
				return nil, nil, err
			}
		}
		var copyErr error
		for j, mt := range in.Mounts {
			ms := MountSpec{Target: mt.Destination, RO: !mt.RW}
			if has(r.Empty, mt.Destination) {
				ms.Empty = true
				s.Mounts = append(s.Mounts, ms)
				continue
			}
			fi, err := os.Stat(mt.Source)
			if err != nil {
				copyErr = err
				break
			}
			ms.File = !fi.IsDir()
			ms.Path = fmt.Sprintf("mounts/%s/%d", c, j)
			src := mt.Source
			if paused { // a consistent copy while frozen, streamed later
				dst := filepath.Join(snap, c, strconv.Itoa(j))
				os.MkdirAll(filepath.Dir(dst), 0o700)
				if _, err := run("cp", "-a", src, dst); err != nil {
					copyErr = err
					break
				}
				src = dst
			}
			*items = append(*items, item{ms.Path, src, !ms.File})
			s.Mounts = append(s.Mounts, ms)
		}
		if paused {
			run("docker", "unpause", c)
		}
		if copyErr != nil {
			cleanup()
			return nil, nil, fmt.Errorf("%s: %w", c, copyErr)
		}
		specs = append(specs, s)
	}
	sj, _ := json.MarshalIndent(specs, "", "  ")
	os.MkdirAll(snap, 0o700)
	specFile := filepath.Join(snap, "containers.json")
	if err := os.WriteFile(specFile, sj, 0o600); err != nil {
		cleanup()
		return nil, nil, err
	}
	tmpImage := filepath.Join(snap, "image.tar")
	if _, err := run("docker", append([]string{"save", "-o", tmpImage}, refs...)...); err != nil {
		cleanup()
		return nil, nil, err
	}
	is, _ := os.Stat(tmpImage)
	m.ImageBytes = is.Size()
	m.Containers = len(specs)
	m.Image = refs[0]
	*items = append([]item{{"image.tar", tmpImage, false}, {"config/containers.json", specFile, false}}, *items...)
	return &m, cleanup, nil
}

// ---------------------------------------------------------------- on the mirror

func sysContainer(sys, c string) string { return "asam-" + sys + "-" + c }

// entryContainer is the container users are sent to.
func entryContainer(m *Manifest) string {
	if m.Kind == "system" {
		return sysContainer(m.Site, m.Entry)
	}
	return container(m.Site)
}

// ensureSysNet gives each system its own internal network (service names like
// "backend" must not clash between systems), 172.30.232.0/24 and up.
func ensureSysNet(sys string) (string, error) {
	net := "asam-sys-" + sys
	if gw, err := dk("network", "inspect", "-f", "{{range .IPAM.Config}}{{.Gateway}}{{end}}", net); err == nil {
		return gw, nil
	}
	used := map[string]bool{}
	out, _ := dk("network", "ls", "--filter", "name=asam", "--format", "{{.Name}}")
	for _, n := range strings.Fields(out) {
		if s, err := dk("network", "inspect", "-f", "{{range .IPAM.Config}}{{.Subnet}}{{end}}", n); err == nil {
			used[s] = true
		}
	}
	for i := 232; i < 255; i++ {
		sub := fmt.Sprintf("172.30.%d.0/24", i)
		if used[sub] {
			continue
		}
		if _, err := dk("network", "create", "--internal", "--subnet", sub, "-o", fmt.Sprintf("com.docker.network.bridge.name=asam-s%d", i), net); err != nil {
			return "", err
		}
		return fmt.Sprintf("172.30.%d.1", i), nil
	}
	return "", errors.New("no free mirror network left")
}

// capFlags: every project uses the mirror's DNS and trusts its certificate, so what it
// sends out (SMS, Telegram) reaches the outbox instead of failing.
func capFlags(gw string) []string {
	ca := filepath.Join(stateDir, "ca.crt")
	// Docker's DNS will not forward from an internal network: the mirror's DNS goes in
	// directly (it also answers the projects' own service names)
	rc := filepath.Join(stateDir, "resolv", gw+".conf")
	os.MkdirAll(filepath.Dir(rc), 0o755)
	os.WriteFile(rc, []byte("nameserver "+gw+"\noptions ndots:0\n"), 0o644)
	return []string{"-v", rc + ":/etc/resolv.conf:ro", "-v", ca + ":/asam/ca.crt:ro",
		"-e", "NODE_EXTRA_CA_CERTS=/asam/ca.crt", "-e", "SSL_CERT_FILE=/asam/ca.crt", "-e", "REQUESTS_CA_BUNDLE=/asam/ca.crt"}
}

func startSystem(m *Manifest, logf logFn) error {
	cur := filepath.Join(siteDir(m.Site), "current")
	specs, err := readSpecs(cur)
	if err != nil {
		return err
	}
	gw, err := ensureSysNet(m.Site)
	if err != nil {
		return err
	}
	// the entry (the web server in front) starts last
	ordered := []ContainerSpec{}
	for _, s := range specs {
		if s.Name != m.Entry {
			ordered = append(ordered, s)
		}
	}
	for _, s := range specs {
		if s.Name == m.Entry {
			ordered = append(ordered, s)
		}
	}
	for _, s := range ordered {
		name := sysContainer(m.Site, s.Name)
		dk("rm", "-f", name)
		args := []string{"run", "-d", "--name", name, "--network", "asam-sys-" + m.Site, "--network-alias", s.Name,
			"--restart", "unless-stopped", "--label", "asam.system=" + m.Site}
		if s.Service != "" {
			args = append(args, "--network-alias", s.Service)
		}
		var lines, extra []string
		for _, e := range s.Env {
			k, _, _ := strings.Cut(e, "=")
			if strings.ContainsAny(e, "\r\n") {
				args = append(args, "-e", k)
				extra = append(extra, e)
				continue
			}
			lines = append(lines, e)
		}
		envFile := filepath.Join(siteDir(m.Site), "env-"+s.Name)
		if err := writeFileAtomic(envFile, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			return err
		}
		args = append(args, "--env-file", envFile)
		args = append(args, capFlags(gw)...)
		if s.WorkingDir != "" {
			args = append(args, "-w", s.WorkingDir)
		}
		if s.User != "" {
			args = append(args, "-u", s.User)
		}
		for j, mt := range s.Mounts {
			host := filepath.Join(cur, filepath.FromSlash(mt.Path))
			if mt.Empty {
				host = filepath.Join(cur, "empty", s.Name, strconv.Itoa(j))
				os.MkdirAll(host, 0o777)
			}
			v := host + ":" + mt.Target
			if mt.RO {
				v += ":ro"
			}
			args = append(args, "-v", v)
		}
		// the container's own entrypoint and command, always explicit (an --entrypoint would drop the image's CMD)
		ep := ""
		cmd := s.Cmd
		if len(s.Entrypoint) > 0 {
			ep = s.Entrypoint[0]
			cmd = append(append([]string{}, s.Entrypoint[1:]...), s.Cmd...)
		}
		args = append(args, "--entrypoint", ep, s.Image)
		args = append(args, cmd...)
		logf("starting %s", s.Name)
		if err := dkIn(nil, nil, extra, args...); err != nil {
			return err
		}
	}
	return waitHealthy(m, 180*time.Second)
}

// finishSystem swaps a system to the unpacked copy in stage; the old copy comes back if the new one fails.
func finishSystem(m *Manifest, sd, stage string, logf logFn) error {
	specs, err := readSpecs(stage)
	if err != nil {
		return err
	}
	for _, s := range specs {
		if _, err := dk("image", "inspect", s.Image); err != nil {
			return fmt.Errorf("image %s missing after load", s.Image)
		}
	}
	_, hadErr := os.Stat(filepath.Join(sd, "current"))
	had := hadErr == nil
	out, _ := dk("ps", "-aq", "--filter", "label=asam.system="+m.Site)
	if ids := strings.Fields(out); len(ids) > 0 {
		logf("stopping the copy that was running")
		dk(append([]string{"rm", "-f"}, ids...)...)
	}
	cur, prev := filepath.Join(sd, "current"), filepath.Join(sd, "previous")
	os.RemoveAll(prev)
	os.Rename(cur, prev)
	if err := os.Rename(stage, cur); err != nil {
		return err
	}
	if err := startSystem(m, logf); err != nil {
		logf("the new copy did not come up: %v", err)
		if had {
			pm, perr := readManifest(prev)
			if perr == nil {
				out, _ := dk("ps", "-aq", "--filter", "label=asam.system="+m.Site)
				if ids := strings.Fields(out); len(ids) > 0 {
					dk(append([]string{"rm", "-f"}, ids...)...)
				}
				failed := filepath.Join(sd, "failed")
				os.RemoveAll(failed)
				os.Rename(cur, failed)
				os.Rename(prev, cur)
				logf("putting back the previous copy (backup of %s)", pm.Day)
				if rerr := startSystem(pm, logf); rerr != nil {
					logf("putting the previous copy back failed too: %v", rerr)
				}
			}
		}
		return err
	}
	if b, err := os.ReadFile(filepath.Join(cur, "config", "containers.json")); err == nil {
		var s []ContainerSpec
		json.Unmarshal(b, &s)
		for _, c := range s {
			cleanImages(m.Site+"-"+strings.ToLower(c.Name), c.Image)
		}
	}
	return nil
}
