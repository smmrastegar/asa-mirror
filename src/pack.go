package main

// pack runs on the factory server after the nightly backup (site-backup.sh):
// the built image, last night's checked dump, the config and the uploaded files
// of one project go into one encrypted .asamirror file.

import (
	"archive/tar"
	"bufio"
	"bytes"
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
	D := filepath.Join(*sites, *site)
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
	latest, err := filepath.EvalSymlinks(filepath.Join(*backups, "latest"))
	if err != nil {
		return fmt.Errorf("no nightly backup: %w", err)
	}
	day := filepath.Base(latest)
	dump := filepath.Join(latest, *site+".dump")
	ds, err := os.Stat(dump)
	if err != nil {
		return fmt.Errorf("no database dump for %s in %s", *site, day)
	}
	confText, err := os.ReadFile(filepath.Join(D, "site.conf"))
	if err != nil {
		return err
	}
	conf := parseConf(string(confText))
	if _, err := os.Stat(filepath.Join(D, "app.env")); err != nil {
		return err
	}

	m := Manifest{Format: 1, Site: *site, Day: day, Created: time.Now().UTC(), Recipient: rec.String(),
		HealthPath: conf["HEALTH_PATH"], HealthHost: conf["HEALTH_HOST"], DumpBytes: ds.Size()}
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
	imageID, err := run("docker", "inspect", "-f", "{{.Image}}", "site-"+*site)
	if err != nil {
		return fmt.Errorf("site-%s has no container: %w", *site, err)
	}
	m.Framework, _ = run("docker", "inspect", "-f", `{{index .Config.Labels "sites.framework"}}`, imageID)
	m.Image = "asamirror/" + *site + ":" + day
	if _, err := run("docker", "tag", imageID, m.Image); err != nil {
		return err
	}
	defer run("docker", "rmi", m.Image) // drops only this extra name
	tmpImage := filepath.Join(K, ".image.tar")
	defer os.Remove(tmpImage)
	if _, err := run("docker", "save", "-o", tmpImage, m.Image); err != nil {
		return err
	}
	is, _ := os.Stat(tmpImage)
	m.ImageBytes = is.Size()

	if m.Tables, err = dumpTables(dump); err != nil {
		return err
	}

	dataDir := filepath.Join(*backups, "data", *site, day)
	var dataEntries []string // dirs and regular files, parents first (WalkDir order)
	if _, err := os.Stat(dataDir); err == nil {
		filepath.WalkDir(dataDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !(d.IsDir() || d.Type().IsRegular()) {
				return nil // symlinks, sockets: not copied
			}
			dataEntries = append(dataEntries, p)
			if !d.IsDir() {
				if fi, e := d.Info(); e == nil {
					m.DataFiles++
					m.DataBytes += fi.Size()
				}
			}
			return nil
		})
	}

	mj, _ := json.MarshalIndent(m, "", "  ")
	out := filepath.Join(K, fmt.Sprintf("%s-%s.asamirror", *site, day))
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
	add := func(name, src string) error {
		s, err := os.Open(src)
		if err != nil {
			return err
		}
		defer s.Close()
		fi, _ := s.Stat()
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: fi.Size(), ModTime: fi.ModTime(), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err = io.Copy(tw, s)
		return err
	}
	// image first: the mirror streams it straight into docker load
	steps := [][2]string{{"image.tar", tmpImage}, {"db.dump", dump}, {"config/site.conf", filepath.Join(D, "site.conf")}, {"config/app.env", filepath.Join(D, "app.env")}}
	if _, err := os.Stat(filepath.Join(D, "site-meta.json")); err == nil {
		steps = append(steps, [2]string{"config/site-meta.json", filepath.Join(D, "site-meta.json")})
	}
	for _, s := range steps {
		if err := add(s[0], s[1]); err != nil {
			return fmt.Errorf("%s: %w", s[0], err)
		}
	}
	for _, p := range dataEntries {
		if err := addData(tw, dataDir, p); err != nil {
			return fmt.Errorf("data %s: %w", p, err)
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

	old, _ := filepath.Glob(filepath.Join(K, *site+"-*.asamirror"))
	sort.Strings(old) // names end in YYYY-MM-DD
	for i := 0; i < len(old)-*keep; i++ {
		os.Remove(old[i])
	}
	fmt.Printf("%s: %s (%d MB; image %d MB, dump %d MB, %d tables, %d files)\n", *site, filepath.Base(out),
		fi.Size()>>20, m.ImageBytes>>20, m.DumpBytes>>20, m.Tables, m.DataFiles)
	return nil
}

// addData writes one data entry with its own mode, owner and time.
func addData(tw *tar.Writer, root, p string) error {
	fi, err := os.Lstat(p)
	if err != nil {
		return err
	}
	h, err := tar.FileInfoHeader(fi, "")
	if err != nil {
		return err
	}
	rel, _ := filepath.Rel(root, p)
	h.Name = "data/" + filepath.ToSlash(rel)
	if fi.IsDir() {
		h.Name = strings.TrimSuffix(h.Name, "/.") + "/"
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
