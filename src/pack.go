package main

// pack runs on the server after the nightly backup (site-backup.sh). A factory
// site: its built image, last night's checked dump, config and uploaded files.
// A system (mirror.json kind "system"): its containers as they run. Either way one
// encrypted .asamirror file.

import (
	"archive/tar"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/klauspost/compress/zstd"
)

// item is one part of the payload: a file, or a whole folder (Tree) kept with owners and modes.
type item struct {
	Name, Src string
	Tree      bool
}

func cmdPack(args []string) error {
	fl := flag.NewFlagSet("pack", flag.ExitOnError)
	site := fl.String("site", "", "project name")
	sites := fl.String("sites", "/srv/sites", "factory sites dir")
	backups := fl.String("backups", "/srv/backups/sites", "nightly backups dir")
	mirror := fl.String("mirror", "/srv/backups/mirror", "mirror keys + output dir")
	keep := fl.Int("keep", 2, "newest .asamirror files kept per project")
	fl.Parse(args)
	if !validSite(*site) {
		return errors.New("usage: asa-mirror pack -site <site>")
	}
	K := filepath.Join(*mirror, *site)
	recText, err := os.ReadFile(filepath.Join(K, "recipient.txt"))
	if err != nil {
		return fmt.Errorf("no mirror key for %s (run keygen first): %w", *site, err)
	}
	rec, err := age.ParseX25519Recipient(strings.TrimSpace(string(recText)))
	if err != nil {
		return err
	}
	keyAge, err := os.ReadFile(filepath.Join(K, "key.age"))
	if err != nil {
		return err
	}
	recipe, err := readRecipe(K)
	if err != nil {
		return fmt.Errorf("mirror.json: %w", err)
	}
	base := Manifest{Format: 2, Site: *site, Created: time.Now().UTC(), Recipient: rec.String(), Telegram: recipe.Telegram}

	var items []item
	var m *Manifest
	var cleanup func()
	if recipe.Kind == "system" {
		base.Day = time.Now().Format("2006-01-02")
		m, cleanup, err = packSystem(*site, K, recipe, base, &items)
	} else {
		m, cleanup, err = packSite(*site, filepath.Join(*sites, *site), K, *backups, base, &items)
	}
	if err != nil {
		return err
	}
	defer cleanup()
	for _, it := range items {
		if it.Tree {
			n, b := countTree(it.Src)
			m.DataFiles += n
			m.DataBytes += b
		}
	}
	if err := ensureApp(K, m, keyAge, rec); err != nil {
		return err
	}
	out := filepath.Join(K, fmt.Sprintf("%s-%s.asamirror", m.Site, m.Day))
	if err := writeArchive(out, m, keyAge, rec, items); err != nil {
		return err
	}
	pruneMirror(K, m.Site, *keep)
	return nil
}

// imageRef names a project's image by its content id: the same program keeps the
// same name every night, so its program file is written (and sent) once. The
// mirror's Docker may use the containerd store, where ids differ, but a name survives.
func imageRef(repo, imageID string) string {
	id := strings.TrimPrefix(imageID, "sha256:")
	if len(id) > 12 {
		id = id[:12]
	}
	return strings.ToLower("asamirror/" + repo + ":" + id)
}

// ensureApp writes <site>-app-<key>.asamirror for the images in m.Images unless it is
// already there for the current key (a new password means a new key: write it again).
func ensureApp(K string, m *Manifest, keyAge []byte, rec age.Recipient) error {
	refs := append([]string{}, m.Images...)
	sort.Strings(refs)
	sum := sha256.Sum256([]byte(strings.Join(refs, " ")))
	m.App = fmt.Sprintf("%s-app-%x.asamirror", m.Site, sum[:6])
	p := filepath.Join(K, m.App)
	if am, _, _, f, err := openBackup(p); err == nil {
		f.Close()
		if am.Recipient == m.Recipient && am.Part == "app" {
			m.ImageBytes = am.ImageBytes
			return nil
		}
	}
	tmp := filepath.Join(K, ".image.tar")
	defer os.Remove(tmp)
	if _, err := run("docker", append([]string{"save", "-o", tmp}, refs...)...); err != nil {
		return err
	}
	is, _ := os.Stat(tmp)
	m.ImageBytes = is.Size()
	am := Manifest{Format: 2, Part: "app", Site: m.Site, Day: m.Day, Created: m.Created, Commit: m.Commit, Kind: m.Kind,
		Image: m.Image, Images: m.Images, ImageBytes: m.ImageBytes, Recipient: m.Recipient}
	return writeArchive(p, &am, keyAge, rec, []item{{"image.tar", tmp, false}})
}

// pruneMirror keeps the newest nightly files and the program files they need.
func pruneMirror(K, site string, keep int) {
	ents, _ := os.ReadDir(K)
	var days, apps []string
	for _, e := range ents {
		switch n := e.Name(); {
		case isDayFile(site, n):
			days = append(days, n)
		case isAppFile(site, n):
			apps = append(apps, n)
		}
	}
	sort.Strings(days) // names end in YYYY-MM-DD
	for len(days) > keep {
		os.Remove(filepath.Join(K, days[0]))
		days = days[1:]
	}
	used := map[string]bool{}
	for _, d := range days {
		if dm, _, _, f, err := openBackup(filepath.Join(K, d)); err == nil {
			f.Close()
			used[dm.App] = true
		} else {
			return // unreadable nightly file: keep every program file
		}
	}
	for _, a := range apps {
		if !used[a] {
			os.Remove(filepath.Join(K, a))
		}
	}
}

func packSite(site, D, K, backups string, base Manifest, items *[]item) (*Manifest, func(), error) {
	m := base
	noop := func() {}
	latest, err := filepath.EvalSymlinks(filepath.Join(backups, "latest"))
	if err != nil {
		return nil, noop, fmt.Errorf("no nightly backup: %w", err)
	}
	m.Day = filepath.Base(latest)
	dump := filepath.Join(latest, site+".dump")
	ds, err := os.Stat(dump)
	if err != nil {
		return nil, noop, fmt.Errorf("no database dump for %s in %s", site, m.Day)
	}
	m.DumpBytes = ds.Size()
	confText, err := os.ReadFile(filepath.Join(D, "site.conf"))
	if err != nil {
		return nil, noop, err
	}
	conf := parseConf(string(confText))
	if _, err := os.Stat(filepath.Join(D, "app.env")); err != nil {
		return nil, noop, err
	}
	m.HealthPath, m.HealthHost = conf["HEALTH_PATH"], conf["HEALTH_HOST"]
	m.Port, _ = strconv.Atoi(conf["PORT"])
	m.Storage = strings.Fields(conf["STORAGE"])
	if b, err := os.ReadFile(filepath.Join(D, "current")); err == nil {
		m.Commit = strings.TrimSpace(string(b))
	}
	var meta struct {
		Domains []string `json:"domains"`
	}
	if b, err := os.ReadFile(filepath.Join(D, "site-meta.json")); err == nil {
		json.Unmarshal(b, &meta)
		m.Domains = meta.Domains
	}
	// the running image, saved under a name of its own: the mirror's Docker may use
	// the containerd image store, where image IDs differ, but a name survives
	imageID, err := run("docker", "inspect", "-f", "{{.Image}}", "site-"+site)
	if err != nil {
		return nil, noop, fmt.Errorf("site-%s has no container: %w", site, err)
	}
	m.Framework, _ = run("docker", "inspect", "-f", `{{index .Config.Labels "sites.framework"}}`, imageID)
	m.Image = imageRef(site, imageID)
	m.Images = []string{m.Image}
	if _, err := run("docker", "tag", imageID, m.Image); err != nil {
		return nil, noop, err
	}
	cleanup := func() { run("docker", "rmi", m.Image) } // rmi drops only this extra name
	if m.Tables, err = dumpTables(dump); err != nil {
		cleanup()
		return nil, noop, err
	}
	*items = append(*items, item{"db.dump", dump, false},
		item{"config/site.conf", filepath.Join(D, "site.conf"), false}, item{"config/app.env", filepath.Join(D, "app.env"), false})
	if _, err := os.Stat(filepath.Join(D, "site-meta.json")); err == nil {
		*items = append(*items, item{"config/site-meta.json", filepath.Join(D, "site-meta.json"), false})
	}
	if dataDir := filepath.Join(backups, "data", site, m.Day); isDir(dataDir) {
		*items = append(*items, item{"data", dataDir, true})
	}
	return &m, cleanup, nil
}

func isDir(p string) bool { fi, err := os.Stat(p); return err == nil && fi.IsDir() }

func countTree(root string) (n int, b int64) {
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, e := d.Info(); e == nil {
				n++
				b += fi.Size()
			}
		}
		return nil
	})
	return
}

func writeArchive(out string, m *Manifest, keyAge []byte, rec age.Recipient, items []item) error {
	mj, _ := json.MarshalIndent(m, "", "  ")
	f, err := os.OpenFile(out+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(out + ".tmp")
	bw := bufio.NewWriterSize(f, 1<<20)
	bw.WriteString(magic)
	writeBlock(bw, mj)
	writeBlock(bw, keyAge)
	aw, err := age.Encrypt(bw, rec)
	if err != nil {
		return err
	}
	zw, err := zstd.NewWriter(aw, zstd.WithEncoderConcurrency(2))
	if err != nil {
		return err
	}
	tw := tar.NewWriter(zw)
	for _, it := range items {
		if it.Tree {
			err = addTree(tw, it.Src, it.Name)
		} else {
			err = addEntry(tw, it.Src, it.Name)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", it.Name, err)
		}
	}
	for _, c := range []io.Closer{tw, zw, aw} {
		if err := c.Close(); err != nil {
			return err
		}
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	f.Close()
	if err := os.Rename(out+".tmp", out); err != nil {
		return err
	}
	fi, _ := os.Stat(out)
	fmt.Printf("%s: %s (%d MB; images %d MB, dump %d MB, %d tables, %d files)\n", m.Site, filepath.Base(out),
		fi.Size()>>20, m.ImageBytes>>20, m.DumpBytes>>20, m.Tables, m.DataFiles)
	return nil
}

// addTree writes a folder (dirs + regular files) with its own modes, owners and times.
func addTree(tw *tar.Writer, root, prefix string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !(d.IsDir() || d.Type().IsRegular()) {
			return nil // symlinks, sockets: not copied
		}
		rel, _ := filepath.Rel(root, p)
		name := prefix
		if rel != "." {
			name += "/" + filepath.ToSlash(rel)
		}
		return addEntry(tw, p, name)
	})
}

func addEntry(tw *tar.Writer, p, name string) error {
	fi, err := os.Lstat(p)
	if err != nil {
		return err
	}
	h, err := tar.FileInfoHeader(fi, "")
	if err != nil {
		return err
	}
	h.Name = name
	if fi.IsDir() {
		h.Name += "/"
		return tw.WriteHeader(h)
	}
	if err := tw.WriteHeader(h); err != nil {
		return err
	}
	s, err := os.Open(p)
	if err != nil {
		return err
	}
	defer s.Close()
	_, err = io.Copy(tw, s)
	return err
}

// dumpTables counts TABLE DATA entries with the factory Postgres's own pg_restore.
func dumpTables(dump string) (int, error) {
	f, err := os.Open(dump)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	c := exec.Command("docker", "exec", "-i", "sites-postgres", "pg_restore", "--list")
	c.Stdin = f
	out, err := c.Output()
	if err != nil {
		return 0, fmt.Errorf("dump unreadable: %w", err)
	}
	return bytes.Count(out, []byte(" TABLE DATA ")), nil
}

func run(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s %s: %v: %s", name, args[0], err, lastLines(string(out), 5))
	}
	return strings.TrimSpace(string(out)), nil
}

func lastLines(s string, n int) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, "\n")
}
