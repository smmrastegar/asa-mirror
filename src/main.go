// asa-mirror: offline recovery mirror for the hosting factory's projects.
// See runbook/mirror/README.md.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

var version = "dev" // set with -ldflags "-X main.version=..."

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "keygen":
		err = cmdKeygen(os.Args[2:])
	case "pack":
		err = cmdPack(os.Args[2:])
	case "inspect":
		err = cmdInspect(os.Args[2:])
	case "load":
		err = cmdLoad(os.Args[2:])
	case "status":
		err = cmdStatus()
	case "serve":
		err = cmdServe(os.Args[2:])
	case "set-password":
		err = cmdSetPassword()
	case "version":
		fmt.Println(version)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "asa-mirror:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `asa-mirror `+version+`
on the server:
  keygen -dir <dir>        new key for a project (password on stdin or prompted)
  pack -site <site>        build <site>-<day>.asamirror from last night's backup
on the mirror:
  inspect <file>           show what a backup file holds (no password needed)
  load <file>              restore it and start the project (asks for the password)
  status                   projects on this mirror
  serve                    the mirror page and the proxy (run by asa-mirror.service)
  set-password             password for the mirror page
`)
	os.Exit(2)
}

func cmdInspect(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: asa-mirror inspect <file>")
	}
	m, _, _, f, err := openBackup(args[0])
	if err != nil {
		return err
	}
	f.Close()
	b, _ := json.MarshalIndent(m, "", "  ")
	fmt.Println(string(b))
	return nil
}

func cmdLoad(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: asa-mirror load <file>")
	}
	mirrorEnv()
	m, _, _, f, err := openBackup(args[0])
	if err != nil {
		return err
	}
	f.Close()
	fmt.Printf("%s, backup of %s\n", m.Site, m.Day)
	pass, err := readPassword("backup password: ", false)
	if err != nil {
		return err
	}
	return loadBackup(args[0], pass, func(format string, a ...any) {
		fmt.Println(time.Now().Format("15:04:05"), fmt.Sprintf(format, a...))
	})
}

func cmdStatus() error {
	mirrorEnv()
	for _, s := range sitesStatus(true) {
		state := "stopped"
		if s.Running {
			state = fmt.Sprintf("running, answers %d", s.Code)
		}
		fmt.Printf("%-20s backup %s  commit %-8s  %d tables %d rows  loaded %s  %s\n", s.Site, s.Day, s.Commit,
			len(s.Counts), s.Rows, s.LoadedAt.Format("2006-01-02 15:04"), state)
	}
	return nil
}
