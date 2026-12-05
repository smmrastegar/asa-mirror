package main

// The mirror side: load a .asamirror file into the mirror's own Docker and
// Postgres, and keep the projects running. Everything lives in stateDir.

import (
	"archive/tar"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/klauspost/compress/zstd"
)

var (
	stateDir  = "/var/lib/asa-mirror"
	dockerBin = "docker"
)

const (
	pgImage = "postgres:17-alpine"
	netName = "asam-net"
	subnet  = "172.30.231.0/24"
)

type logFn func(format string, a ...any)

// mirrorEnv points every docker call at the mirror's own daemon, never at another Docker on the box.
func mirrorEnv() {
	if v := os.Getenv("ASAM_STATE"); v != "" {
		stateDir = v
	}
	if os.Getenv("DOCKER_HOST") == "" {
		os.Setenv("DOCKER_HOST", "unix:///run/asa-mirror/docker.sock")
	}
	if _, err := os.Stat("/opt/asa-mirror/docker/docker"); err == nil {
		dockerBin = "/opt/asa-mirror/docker/docker"
	}
}

func dk(args ...string) (string, error) { return run(dockerBin, args...) }

// dkIn runs docker with stdin and extra environment (values that must not appear on a command line).
func dkIn(stdin io.Reader, stdout io.Writer, env []string, args ...string) error {
	c := exec.Command(dockerBin, args...)
	c.Stdin = stdin
	c.Env = append(os.Environ(), env...)
	var errb strings.Builder
	c.Stderr = &errb
	if stdout != nil {
		c.Stdout = stdout
	} else {
		c.Stdout = &errb
	}
	if err := c.Run(); err != nil {
		return fmt.Errorf("docker %s: %v: %s", args[0], err, lastLines(errb.String(), 8))
	}
	return nil
}

func psql(db, sql string) (string, error) {
	var out strings.Builder
	err := dkIn(strings.NewReader(sql), &out, nil, "exec", "-i", "asam-pg", "psql", "-U", "postgres", "-d", db, "-v", "ON_ERROR_STOP=1", "-qAt", "-F", "\t")
	return strings.TrimSpace(out.String()), err
}

func secret(p string) (string, error) {
	if b, err := os.ReadFile(p); err == nil && len(b) > 0 {
		return strings.TrimSpace(string(b)), nil
	}
	b := make([]byte, 24)
	rand.Read(b)
	s := hex.EncodeToString(b)
	return s, writeFileAtomic(p, []byte(s+"\n"), 0o600)
}

func ensureInfra(logf logFn) error {
	if err := os.MkdirAll(filepath.Join(stateDir, "sites"), 0o700); err != nil {
		return err
	}
	if _, err := dk("version", "--format", "{{.Server.Version}}"); err != nil {
		return fmt.Errorf("the mirror's Docker is not running (asa-mirror-docker): %w", err)
	}
	if _, err := dk("network", "inspect", netName); err != nil {
		// --internal: no route out, even if this box is ever plugged into a network
		if _, err := dk("network", "create", "--internal", "--subnet", subnet, "-o", "com.docker.network.bridge.name=asam0", netName); err != nil {
			return err
		}
	}
	state, err := dk("inspect", "-f", "{{.State.Running}}", "asam-pg")
	switch {
	case err != nil:
		if _, err := dk("image", "inspect", pgImage); err != nil {
			return errors.New(pgImage + " is missing: run the installer again")
		}
		pw, err := secret(filepath.Join(stateDir, "pg.pass"))
		if err != nil {
			return err
		}
		os.MkdirAll(filepath.Join(stateDir, "pg"), 0o700)
		logf("starting the mirror's Postgres")
		if err := dkIn(nil, nil, []string{"POSTGRES_PASSWORD=" + pw}, "run", "-d", "--name", "asam-pg", "--network", netName,
			"--restart", "unless-stopped", "--shm-size", "256m", "-e", "POSTGRES_PASSWORD",
			"-v", filepath.Join(stateDir, "pg")+":/var/lib/postgresql/data", pgImage); err != nil {
			return err
		}
	case state != "true":
		if _, err := dk("start", "asam-pg"); err != nil {
			return err
		}
	}
	for i := 0; i < 60; i++ {
		if _, err := dk("exec", "asam-pg", "pg_isready", "-U", "postgres", "-q"); err == nil {
			if _, err := psql("postgres", "SELECT 1"); err == nil {
				return nil
			}
		}
		time.Sleep(time.Second)
	}
	return errors.New("Postgres did not come up in 60 s")
}

func siteDir(site string) string   { return filepath.Join(stateDir, "sites", site) }
func dbName(site string) string    { return "site_" + strings.ReplaceAll(site, "-", "_") }
func container(site string) string { return "asam-site-" + site }

// loadBackup is the whole recovery: decrypt, load, restore, start, check.
// The project that is running stays up until the new copy is ready; if the
// new copy does not come up, the previous one is put back.
func loadBackup(file, pass string, logf logFn) error {
	release, err := lockLoad()
	if err != nil {
		return err
	}
	defer release()

	m, keyAge, payload, f, err := openBackup(file)
	if err != nil {
		return err
	}
	defer f.Close()
	logf("project %s, backup of %s (commit %s, %d tables, %d files)", m.Site, m.Day, m.Commit, m.Tables, m.DataFiles)
	id, err := unlockIdentity(keyAge, pass)
	if err != nil {
		return err
	}
	if err := ensureInfra(logf); err != nil {
		return err
	}
	app := ""
	if m.App != "" && !haveImages(m.Images) {
		if app = findApp(file, m.App); app == "" {
			return fmt.Errorf("this backup needs its program file %s (sent with the first backup after each deploy): put it, all its parts, next to %s", m.App, filepath.Base(file))
		}
	}
	need := uint64(m.DumpBytes)*4 + uint64(m.DataBytes) + 1<<30
	if m.App == "" || app != "" {
		need += uint64(m.ImageBytes) * 2
	}
	if free := freeBytes(stateDir); free > 0 && free < need {
		return fmt.Errorf("not enough disk: %d MB free, about %d MB needed", free>>20, need>>20)
	}
	if app != "" {
		if err := loadApp(app, m, pass, logf); err != nil {
			return err
		}
	} else if m.App != "" {
		logf("the program (%s) is already on this mirror: only the data is loaded", m.App)
	}

	sd := siteDir(m.Site)
	stage := filepath.Join(sd, "incoming")
	os.RemoveAll(stage)
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return err
	}
	if err := unpack(payload, id, stage, logf); err != nil {
		os.RemoveAll(stage)
		return err
	}
	mj, _ := json.MarshalIndent(m, "", "  ")
	os.WriteFile(filepath.Join(stage, "manifest.json"), mj, 0o600)
	if _, err := loadCA(); err != nil { // projects trust it for the outbox
		return err
	}
	if m.Kind == "system" {
		if err := finishSystem(m, sd, stage, logf); err != nil {
			return err
		}
		lj, _ := json.Marshal(map[string]any{"file": filepath.Base(file), "loadedAt": time.Now()})
		os.WriteFile(filepath.Join(sd, "loaded.json"), lj, 0o600)
		logf("ready: %s from the backup of %s", m.Site, m.Day)
		return nil
	}
	if _, err := dk("image", "inspect", m.Image); err != nil {
		return fmt.Errorf("image %s missing after load", m.Image)
	}

	db := dbName(m.Site)
	pw, err := secret(filepath.Join(sd, "db.pass"))
	if err != nil {
		return err
	}
	logf("restoring the database into %s_new", db)
	if _, err := psql("postgres", fmt.Sprintf(`DO $$ BEGIN
  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '%[1]s') THEN CREATE ROLE "%[1]s" LOGIN PASSWORD '%[2]s';
  ELSE ALTER ROLE "%[1]s" LOGIN PASSWORD '%[2]s'; END IF; END $$;`, db, pw)); err != nil {
		return err
	}
	if _, err := psql("postgres", fmt.Sprintf(`DROP DATABASE IF EXISTS "%[1]s_new" WITH (FORCE);`, db)); err != nil {
		return err
	}
	if _, err := psql("postgres", fmt.Sprintf(`CREATE DATABASE "%[1]s_new" OWNER "%[1]s";`, db)); err != nil {
		return err
	}
	dump, err := os.Open(filepath.Join(stage, "db.dump"))
	if err != nil {
		return err
	}
	// as the project's own role, like the factory: objects end up owned by it
	err = dkIn(dump, nil, nil, "exec", "-i", "asam-pg", "pg_restore", "-U", db, "-d", db+"_new",
		"--no-owner", "--no-privileges", "--single-transaction", "--exit-on-error")
	dump.Close()
	if err != nil {
		return fmt.Errorf("database restore failed, nothing changed: %w", err)
	}
	counts, err := tableCounts(db + "_new")
	if err != nil {
		return err
	}
	var rows int64
	for _, c := range counts {
		rows += c.Rows
	}
	logf("database ok: %d tables, %d rows", len(counts), rows)
	if len(counts) != m.Tables {
		logf("note: the dump lists %d tables with data, the database has %d", m.Tables, len(counts))
	}
	cj, _ := json.MarshalIndent(counts, "", "  ")
	os.WriteFile(filepath.Join(stage, "tables.json"), cj, 0o600)

	// switch over: stop the old copy, keep what was written on the mirror, swap
	had := false
	if v, _ := psql("postgres", fmt.Sprintf(`SELECT 1 FROM pg_database WHERE datname = '%s'`, db)); v == "1" {
		had = true
	}
	dk("stop", "-t", "20", container(m.Site))
	if had {
		before := filepath.Join(sd, "before-"+time.Now().Format("20060102-150405")+".dump")
		out, err := os.OpenFile(before, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		err = dkIn(nil, out, nil, "exec", "asam-pg", "pg_dump", "-U", "postgres", "-Fc", db)
		out.Close()
		if err != nil {
			dk("start", container(m.Site))
			return fmt.Errorf("could not save the mirror's current database, nothing changed: %w", err)
		}
		logf("the mirror's previous database is saved in %s", filepath.Base(before))
		prune(filepath.Join(sd, "before-*.dump"), 3)
	}
	swap := fmt.Sprintf(`DROP DATABASE IF EXISTS "%[1]s_prev" WITH (FORCE);`, db)
	if had {
		swap += fmt.Sprintf(`ALTER DATABASE "%[1]s" RENAME TO "%[1]s_prev";`, db)
	}
	swap += fmt.Sprintf(`ALTER DATABASE "%[1]s_new" RENAME TO "%[1]s";`, db)
	for _, stmt := range strings.SplitAfter(swap, ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := psql("postgres", stmt); err != nil {
			return err
		}
	}
	cur, prev := filepath.Join(sd, "current"), filepath.Join(sd, "previous")
	os.RemoveAll(prev)
	os.Rename(cur, prev)
	if err := os.Rename(stage, cur); err != nil {
		return err
	}

	if err := startSite(m, logf); err != nil {
		logf("the new copy did not come up: %v", err)
		if had {
			if rerr := rollback(m.Site, logf); rerr != nil {
				logf("putting the previous copy back failed too: %v", rerr)
			}
		}
		return err
	}
	lj, _ := json.Marshal(map[string]any{"file": filepath.Base(file), "loadedAt": time.Now()})
	os.WriteFile(filepath.Join(sd, "loaded.json"), lj, 0o600)
	psql("postgres", fmt.Sprintf(`DROP DATABASE IF EXISTS "%s_prev" WITH (FORCE);`, db))
	cleanImages(m.Site, m.Image)
	logf("ready: %s from the backup of %s", m.Site, m.Day)
	return nil
}

func rollback(site string, logf logFn) error {
	sd, db := siteDir(site), dbName(site)
	prev := filepath.Join(sd, "previous")
	pm, err := readManifest(prev)
	if err != nil {
		return err
	}
	dk("rm", "-f", container(site))
	for _, s := range []string{
		fmt.Sprintf(`DROP DATABASE IF EXISTS "%s_failed" WITH (FORCE);`, db),
		fmt.Sprintf(`ALTER DATABASE "%[1]s" RENAME TO "%[1]s_failed";`, db),
		fmt.Sprintf(`ALTER DATABASE "%[1]s_prev" RENAME TO "%[1]s";`, db),
	} {
		if _, err := psql("postgres", s); err != nil {
			return err
		}
	}
	failed := filepath.Join(sd, "failed")
	os.RemoveAll(failed)
	os.Rename(filepath.Join(sd, "current"), failed)
	if err := os.Rename(prev, filepath.Join(sd, "current")); err != nil {
		return err
	}
	logf("putting back the previous copy (backup of %s)", pm.Day)
	return startSite(pm, logf)
}

func haveImages(imgs []string) bool {
	for _, img := range imgs {
		if _, err := dk("image", "inspect", img); err != nil {
			return false
		}
	}
	return len(imgs) > 0
}

// findApp looks for a program file (one file or its .001 parts) next to the nightly
// file and in the upload folder.
func findApp(file, name string) string {
	for _, dir := range []string{filepath.Dir(file), filepath.Join(stateDir, "inbox")} {
		for _, p := range []string{filepath.Join(dir, name), filepath.Join(dir, name+".001")} {
			if _, _, err := backupParts(p); err == nil {
				return p
			}
		}
	}
	return ""
}

// loadApp loads the images of a program file into the mirror's Docker.
func loadApp(p string, m *Manifest, pass string, logf logFn) error {
	am, keyAge, payload, f, err := openBackup(p)
	if err != nil {
		return err
	}
	defer f.Close()
	if am.Part != "app" || am.Site != m.Site {
		return fmt.Errorf("%s is not the program file of %s", filepath.Base(p), m.Site)
	}
	id, err := unlockIdentity(keyAge, pass)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(stateDir, ".app-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := unpack(payload, id, tmp, logf); err != nil {
		return err
	}
	if !haveImages(m.Images) {
		return fmt.Errorf("%s did not hold the images this backup needs", filepath.Base(p))
	}
	return nil
}

// unpack streams the payload: image.tar straight into docker load, the rest into dir.
func unpack(payload io.Reader, id age.Identity, dir string, logf logFn) error {
	ar, err := age.Decrypt(payload, id)
	if err != nil {
		return fmt.Errorf("cannot decrypt: %w", err)
	}
	zr, err := zstd.NewReader(ar)
	if err != nil {
		return err
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	type dirMeta struct {
		p        string
		mode     os.FileMode
		uid, gid int
		mt       time.Time
	}
	var dirs []dirMeta
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("backup file damaged: %w", err)
		}
		if h.Name == "image.tar" {
			logf("loading the program image (%d MB)", h.Size>>20)
			if err := dkIn(tr, nil, nil, "load", "-q"); err != nil {
				return err
			}
			continue
		}
		name := path.Clean(h.Name)
		if name == "." || name == ".." || strings.HasPrefix(name, "../") || path.IsAbs(name) {
			return fmt.Errorf("unsafe path in backup: %q", h.Name)
		}
		dst := filepath.Join(dir, filepath.FromSlash(name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o700); err != nil {
				return err
			}
			dirs = append(dirs, dirMeta{dst, h.FileInfo().Mode().Perm(), h.Uid, h.Gid, h.ModTime})
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return err
			}
			w, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				return err
			}
			_, err = io.Copy(w, tr)
			w.Close()
			if err != nil {
				return fmt.Errorf("backup file damaged: %w", err)
			}
			os.Chmod(dst, h.FileInfo().Mode().Perm())
			os.Lchown(dst, h.Uid, h.Gid)
			os.Chtimes(dst, h.ModTime, h.ModTime)
		}
	}
	// read to the very end: age checks the last chunk only there (truncation)
	if _, err := io.Copy(io.Discard, zr); err != nil {
		return fmt.Errorf("backup file damaged at the end: %w", err)
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		os.Chmod(d.p, d.mode)
		os.Lchown(d.p, d.uid, d.gid)
		os.Chtimes(d.p, d.mt, d.mt)
	}
	return nil
}

type tableCount struct {
	Table string `json:"table"`
	Rows  int64  `json:"rows"`
}

func tableCounts(db string) ([]tableCount, error) {
	out, err := psql(db, `SELECT format('SELECT %L, count(*) FROM %I.%I', n.nspname || '.' || c.relname, n.nspname, c.relname)
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE c.relkind IN ('r', 'p') AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg_toast%'
 ORDER BY 1 \gexec`)
	if err != nil {
		return nil, err
	}
	var res []tableCount
	for _, l := range strings.Split(out, "\n") {
		t, n, ok := strings.Cut(l, "\t")
		if !ok {
			continue
		}
		v, _ := strconv.ParseInt(n, 10, 64)
		res = append(res, tableCount{t, v})
	}
	return res, nil
}

func readManifest(dir string) (*Manifest, error) {
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var m Manifest
	return &m, json.Unmarshal(b, &m)
}

// startSite runs the project from <site>/current on the internal network and waits for it.
func startSite(m *Manifest, logf logFn) error {
	sd := siteDir(m.Site)
	cur := filepath.Join(sd, "current")
	db := dbName(m.Site)
	pw, err := secret(filepath.Join(sd, "db.pass"))
	if err != nil {
		return err
	}
	envText, err := os.ReadFile(filepath.Join(cur, "config", "app.env"))
	if err != nil {
		return err
	}
	var lines, extra []string
	var multi []string
	for _, e := range parseDotenv(string(envText)) {
		if v, ok := rewriteDBURL(e.V, db, pw, db); ok {
			e.V = v
		}
		if strings.ContainsAny(e.V, "\r\n") {
			// docker --env-file cannot carry a newline (PEM keys): pass it from our environment
			multi = append(multi, e.K)
			extra = append(extra, e.K+"="+e.V)
			continue
		}
		lines = append(lines, e.K+"="+e.V)
	}
	envFile := filepath.Join(sd, "run.env")
	if err := writeFileAtomic(envFile, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	port := m.Port
	if port == 0 {
		port = 3000
	}
	name := container(m.Site)
	dk("rm", "-f", name)
	args := []string{"run", "-d", "--name", name, "--hostname", m.Site, "--network", netName, "--restart", "unless-stopped",
		"--label", "asam.site=" + m.Site, "--env-file", envFile}
	for _, k := range multi {
		args = append(args, "-e", k)
	}
	args = append(args, capFlags(strings.TrimSuffix(subnet, "0/24")+"1")...)
	if m.Framework == "python" {
		hosts := strings.Join(append(append([]string{}, m.Domains...), "127.0.0.1", "localhost", m.Site), ",")
		var origins []string
		for _, d := range m.Domains {
			origins = append(origins, "https://"+d)
		}
		have := string(envText)
		for _, kv := range []string{"DJANGO_ALLOWED_HOSTS=" + hosts, "ALLOWED_HOSTS=" + hosts, "CSRF_TRUSTED_ORIGINS=" + strings.Join(origins, ",")} {
			if !strings.Contains(have, strings.SplitN(kv, "=", 2)[0]+"=") {
				args = append(args, "-e", kv)
			}
		}
	}
	for _, p := range m.Storage {
		p = strings.Trim(p, "/")
		host := filepath.Join(cur, "data", filepath.FromSlash(p))
		if err := os.MkdirAll(host, 0o755); err != nil {
			return err
		}
		if ents, _ := os.ReadDir(host); len(ents) == 0 {
			// empty: seed from the image, as the factory does, so files from the repo are not hidden
			if cid, err := dk("create", m.Image); err == nil {
				dk("cp", cid+":/app/"+p+"/.", host+"/")
				dk("rm", cid)
			}
		}
		args = append(args, "-v", host+":/app/"+p)
	}
	args = append(args, "-e", "PORT="+strconv.Itoa(port), "-e", "HOSTNAME=0.0.0.0", m.Image)
	logf("starting %s", m.Site)
	if err := dkIn(nil, nil, extra, args...); err != nil {
		return err
	}
	return waitHealthy(m, 180*time.Second)
}

func containerIP(name string) string {
	ip, _ := dk("inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", name)
	return ip
}

func healthHost(m *Manifest) string {
	if m.HealthHost != "" {
		return m.HealthHost
	}
	if len(m.Domains) > 0 {
		return m.Domains[0]
	}
	return m.Site
}

func probe(m *Manifest, timeout time.Duration) (int, error) {
	ip := containerIP(entryContainer(m))
	if ip == "" {
		return 0, errors.New("no address")
	}
	p := m.HealthPath
	if p == "" {
		p = "/"
	}
	req, _ := http.NewRequest("GET", fmt.Sprintf("http://%s:%d%s", ip, portOf(m), p), nil)
	req.Host = healthHost(m)
	req.Header.Set("X-Forwarded-Proto", "https")
	c := http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

func portOf(m *Manifest) int {
	if m.Port == 0 {
		return 3000
	}
	return m.Port
}

func waitHealthy(m *Manifest, limit time.Duration) error {
	name := entryContainer(m)
	deadline := time.Now().Add(limit)
	for {
		if st, _ := dk("inspect", "-f", "{{.State.Running}}", name); st != "true" {
			logs, _ := dk("logs", "--tail", "30", name)
			return fmt.Errorf("the program stopped:\n%s", logs)
		}
		code, err := probe(m, 5*time.Second)
		if err == nil && code < 500 {
			return nil
		}
		if time.Now().After(deadline) {
			logs, _ := dk("logs", "--tail", "30", name)
			return fmt.Errorf("no healthy answer in %s (last: %d %v):\n%s", limit, code, err, logs)
		}
		time.Sleep(2 * time.Second)
	}
}

func prune(glob string, keep int) {
	old, _ := filepath.Glob(glob)
	sort.Strings(old)
	for i := 0; i < len(old)-keep; i++ {
		os.Remove(old[i])
	}
}

func cleanImages(site, keep string) {
	out, _ := dk("images", "asamirror/"+site, "--format", "{{.Repository}}:{{.Tag}}")
	for _, img := range strings.Fields(out) {
		if img != keep {
			dk("rmi", img)
		}
	}
}

type siteStatus struct {
	Manifest
	LoadedAt time.Time    `json:"loadedAt"`
	File     string       `json:"file"`
	Running  bool         `json:"running"`
	Healthy  bool         `json:"healthy"`
	Code     int          `json:"code"`
	Rows     int64        `json:"rows"`
	Counts   []tableCount `json:"counts"`
}

func sitesStatus(withHealth bool) []siteStatus {
	res := []siteStatus{}
	dirs, _ := filepath.Glob(filepath.Join(stateDir, "sites", "*", "current"))
	for _, d := range dirs {
		m, err := readManifest(d)
		if err != nil {
			continue
		}
		s := siteStatus{Manifest: *m}
		if b, err := os.ReadFile(filepath.Join(filepath.Dir(d), "loaded.json")); err == nil {
			json.Unmarshal(b, &s)
		}
		if b, err := os.ReadFile(filepath.Join(d, "tables.json")); err == nil {
			json.Unmarshal(b, &s.Counts)
			for _, c := range s.Counts {
				s.Rows += c.Rows
			}
		}
		st, _ := dk("inspect", "-f", "{{.State.Running}}", entryContainer(m))
		s.Running = st == "true"
		if withHealth && s.Running {
			s.Code, _ = probe(m, 3*time.Second)
			s.Healthy = s.Code > 0 && s.Code < 500
		}
		res = append(res, s)
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Site < res[j].Site })
	return res
}
