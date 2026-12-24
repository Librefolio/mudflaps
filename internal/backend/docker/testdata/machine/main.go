// Command machine is the workload of the docker backend's integration tests:
// a static binary that serves until it is told to stop, plus the few commands
// the tests exec in it (its image is FROM scratch, so there is no shell).
//
//	machine [serve]          run until SIGTERM (then exit 0) or SIGINT (130);
//	                         CRASH_AFTER=<duration> CRASH_CODE=<n> exit early;
//	                         RUN_AS=<uid> drop from root to that user first;
//	                         with PORT=<n>, serve HTTP there:
//	                           /             "hello from <FLY_MACHINE_ID>"
//	                           /whoami       the process's uid
//	                           /flyapi?path= GET path on /.fly/api, answer "<status> <body>"
//	                           /suspend-self suspend this machine through /.fly/api
//	machine echo ARGS…       print ARGS to stdout
//	machine stderr ARGS…     print ARGS to stderr
//	machine exit N           exit with code N
//	machine cat PATH         print a file
//	machine write PATH TEXT  write a file
//	machine env NAME         print an environment variable
//	machine pwd              print the working directory
//	machine give UID         give /.fly/api to a user, as root
//	machine flyapi PATH      GET path on /.fly/api, print "<status> <body>"
//	machine get URL          print the body of an HTTP GET (exit 1 unless 200)
package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	args := os.Args[1:]
	if len(args) == 0 || args[0] == "serve" {
		serve()
		return
	}
	switch {
	case args[0] == "echo":
		fmt.Println(strings.Join(args[1:], " "))
	case args[0] == "stderr":
		fmt.Fprintln(os.Stderr, strings.Join(args[1:], " "))
	case args[0] == "exit" && len(args) == 2:
		code, _ := strconv.Atoi(args[1])
		os.Exit(code)
	case args[0] == "cat" && len(args) == 2:
		data, err := os.ReadFile(args[1])
		if err != nil {
			fail(err)
		}
		_, _ = os.Stdout.Write(data)
	case args[0] == "write" && len(args) == 3:
		if err := os.WriteFile(args[1], []byte(args[2]), 0o644); err != nil {
			fail(err)
		}
	case args[0] == "env" && len(args) == 2:
		fmt.Println(os.Getenv(args[1]))
	case args[0] == "uid":
		fmt.Println(os.Getuid())
	case args[0] == "give" && len(args) == 2:
		uid, err := strconv.Atoi(args[1])
		if err == nil {
			err = os.Chown("/.fly/api", uid, -1)
		}
		if err != nil {
			fail(err)
		}
	case args[0] == "flyapi" && len(args) == 2:
		out, err := getFlyAPI(args[1])
		if err != nil {
			fail(err)
		}
		fmt.Print(out)
	case args[0] == "pwd":
		dir, err := os.Getwd()
		if err != nil {
			fail(err)
		}
		fmt.Println(dir)
	case args[0] == "get" && len(args) == 2:
		client := &http.Client{Timeout: 10 * time.Second}
		resp, err := client.Get(args[1])
		if err != nil {
			fail(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			fail(fmt.Errorf("GET %s: %s", args[1], resp.Status))
		}
		_, _ = os.Stdout.Write(body)
	default:
		fail(fmt.Errorf("unknown command %q", strings.Join(args, " ")))
	}
}

// serve waits for SIGTERM, and exits 0, or for SIGINT, and exits 130; or it
// exits on its own after CRASH_AFTER with CRASH_CODE. With RUN_AS it first drops
// to that user, as an entrypoint does; with PORT it also serves HTTP. As PID 1
// it ignores the signals it does not handle.
func serve() {
	if as := os.Getenv("RUN_AS"); as != "" {
		if err := runAs(as); err != nil {
			fail(err)
		}
	}
	if port := os.Getenv("PORT"); port != "" {
		go serveHTTP(port)
	}
	if after := os.Getenv("CRASH_AFTER"); after != "" {
		d, err := time.ParseDuration(after)
		if err != nil {
			fail(err)
		}
		code, _ := strconv.Atoi(os.Getenv("CRASH_CODE"))
		time.AfterFunc(d, func() { os.Exit(code) })
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	if <-sig == syscall.SIGINT {
		os.Exit(130)
	}
	os.Exit(0)
}

// runAs drops from root to a user, and to the group of the same number.
func runAs(user string) error {
	uid, err := strconv.Atoi(user)
	if err != nil {
		return err
	}
	if err := syscall.Setgroups(nil); err != nil {
		return err
	}
	if err := syscall.Setgid(uid); err != nil {
		return err
	}
	return syscall.Setuid(uid)
}

// flyAPI is an HTTP client for the machine's /.fly/api socket.
var flyAPI = &http.Client{Transport: &http.Transport{
	DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", "/.fly/api")
	},
}}

// getFlyAPI sends a GET over /.fly/api and returns "<status> <body>".
func getFlyAPI(path string) (string, error) {
	resp, err := flyAPI.Get("http://flaps" + path)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return fmt.Sprintf("%d %s", resp.StatusCode, body), err
}

func serveHTTP(port string) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "hello from", os.Getenv("FLY_MACHINE_ID"))
	})
	mux.HandleFunc("/whoami", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, os.Getuid())
	})
	mux.HandleFunc("/flyapi", func(w http.ResponseWriter, r *http.Request) {
		out, err := getFlyAPI(r.URL.Query().Get("path"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, out)
	})
	mux.HandleFunc("/suspend-self", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintln(w, "suspending")
		go func() {
			time.Sleep(200 * time.Millisecond) // let the answer leave first
			path := "/v1/apps/" + os.Getenv("FLY_APP_NAME") + "/machines/" + os.Getenv("FLY_MACHINE_ID") + "/suspend"
			resp, err := flyAPI.Post("http://flaps"+path, "application/json", nil)
			if err != nil {
				fmt.Fprintln(os.Stderr, "suspend-self:", err)
				return
			}
			_ = resp.Body.Close()
		}()
	})
	if err := http.ListenAndServe(":"+port, mux); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "machine:", err)
	os.Exit(2)
}
