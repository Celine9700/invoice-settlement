// Package harness starts real PostgreSQL, devchain and service processes in a
// temporary directory for the tests, the demo and the benchmark.
package harness

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"settlement/devchain"
	"settlement/fixtures"
	"settlement/service"
)

// Root is the module directory.
func Root() string {
	d, err := os.Getwd()
	for err == nil && d != "/" {
		if _, e := os.Stat(filepath.Join(d, "go.mod")); e == nil {
			return d
		}
		d = filepath.Dir(d)
	}
	panic("module root not found")
}

// Bin returns a binary that `make build` put in bin/.
func Bin(name string) string { return filepath.Join(Root(), "bin", name) }

// Postgres is a temporary cluster that listens on a Unix socket.
type Postgres struct {
	dir   string
	cmd   *exec.Cmd
	stdin io.Closer
	n     atomic.Int64
}

func pgTool(name string) string {
	if d := os.Getenv("PG_BIN"); d != "" {
		return filepath.Join(d, name)
	}
	return name
}

// StartPostgres starts a cluster with fsync enabled when durable is true.
// Tests can turn it off because they only kill the service.
func StartPostgres(durable bool) (*Postgres, error) {
	dir, err := os.MkdirTemp("/tmp", "p3-pg-")
	if err != nil {
		return nil, err
	}
	p := &Postgres{dir: dir}
	data := filepath.Join(dir, "data")
	if out, err := exec.Command(pgTool("initdb"), "-D", data, "-U", "postgres", "-A", "trust", "-N", "-E", "UTF8", "--locale=C").CombinedOutput(); err != nil {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("initdb: %w\n%s", err, out)
	}
	fsync := "off"
	if durable {
		fsync = "on"
	}
	// The shell stops PostgreSQL when the pipe closes. A test that dies
	// halfway through shouldn't leave a database server running.
	script := `"$@" >"$0" 2>&1 & pid=$!; cat >/dev/null; kill -INT $pid; wait $pid; rm -rf "${0%/log}"`
	p.cmd = exec.Command("sh", "-c", script, filepath.Join(dir, "log"), pgTool("postgres"), "-D", data,
		"-k", dir, "-c", "listen_addresses=", "-c", "fsync="+fsync, "-c", "synchronous_commit="+fsync,
		"-c", "max_connections=200", "-c", "shared_buffers=128MB")
	if p.stdin, err = p.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	if err := p.cmd.Start(); err != nil {
		return nil, err
	}
	err = Wait(20*time.Second, func() (bool, error) {
		c, err := pgx.Connect(context.Background(), p.dsn("postgres"))
		if err != nil {
			return false, nil
		}
		return true, c.Close(context.Background())
	})
	if err != nil {
		log, _ := os.ReadFile(filepath.Join(dir, "log"))
		p.Stop()
		return nil, fmt.Errorf("postgres did not start: %w\n%s", err, log)
	}
	return p, nil
}

func (p *Postgres) dsn(db string) string {
	return fmt.Sprintf("host=%s user=postgres dbname=%s", p.dir, db)
}

// NewDB creates an empty database and returns its connection string.
func (p *Postgres) NewDB(ctx context.Context) (string, error) {
	c, err := pgx.Connect(ctx, p.dsn("postgres"))
	if err != nil {
		return "", err
	}
	defer c.Close(ctx)
	name := fmt.Sprintf("settlement_%d", p.n.Add(1))
	_, err = c.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE template0")
	return p.dsn(name), err
}

func (p *Postgres) Stop() {
	p.stdin.Close()
	p.cmd.Wait()
	os.RemoveAll(p.dir)
}

// Wait polls f until it returns true, reports an error or times out.
func Wait(limit time.Duration, f func() (bool, error)) error {
	for end := time.Now().Add(limit); ; time.Sleep(10 * time.Millisecond) {
		ok, err := f()
		if ok || err != nil {
			return err
		}
		if time.Now().After(end) {
			return errors.New("timed out")
		}
	}
}

// Proc is a child process whose standard output is read line by line.
type Proc struct {
	cmd   *exec.Cmd
	stdin io.Closer
	lines chan string
	log   string
}

func start(logFile string, env []string, bin string, args ...string) (*Proc, error) {
	p := &Proc{cmd: exec.Command(bin, args...), lines: make(chan string, 64), log: logFile}
	p.cmd.Env = append(os.Environ(), env...)
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	p.cmd.Stderr = f
	if p.stdin, err = p.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	out, err := p.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := p.cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		defer close(p.lines)
		for sc := bufio.NewScanner(out); sc.Scan(); {
			p.lines <- sc.Text()
		}
	}()
	return p, nil
}

// Line waits for a line of standard output with this prefix.
func (p *Proc) Line(prefix string, limit time.Duration) (string, error) {
	timer := time.After(limit)
	for {
		select {
		case l, ok := <-p.lines:
			if !ok {
				log, _ := os.ReadFile(p.log)
				return "", fmt.Errorf("process ended before %q\n%s", prefix, log)
			}
			if strings.HasPrefix(l, prefix) {
				return l, nil
			}
		case <-timer:
			log, _ := os.ReadFile(p.log)
			return "", fmt.Errorf("no %q within %s\n%s", prefix, limit, log)
		}
	}
}

func (p *Proc) end(sig syscall.Signal) {
	if p == nil || p.cmd.ProcessState != nil {
		return
	}
	p.cmd.Process.Signal(sig)
	p.stdin.Close()
	for range p.lines { // drain, so Wait may close the pipe
	}
	p.cmd.Wait()
}

// Lab is one isolated ledger, database and service.
type Lab struct {
	PG         *Postgres
	DSN        string
	Pool       *pgxpool.Pool
	Chain      *devchain.Client
	URL        string
	DepFile    string
	Deployment fixtures.Deployment
	API        string
	dir        string
	devchain   *Proc
	service    *Proc
	http       *http.Client
}

// NewLab starts a devchain and creates a database, but no service yet.
func NewLab(ctx context.Context, pg *Postgres, extraInvoices int, extraCash int64) (*Lab, error) {
	dir, err := os.MkdirTemp("/tmp", "p3-lab-")
	if err != nil {
		return nil, err
	}
	l := &Lab{PG: pg, dir: dir, DepFile: filepath.Join(dir, "deployment.json"),
		http: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 64}}}
	err = func() error {
		if l.DSN, err = pg.NewDB(ctx); err != nil {
			return err
		}
		if l.Pool, err = pgxpool.New(ctx, l.DSN); err != nil {
			return err
		}
		if l.devchain, err = start(filepath.Join(dir, "devchain.log"), nil, Bin("devchain"), "-deployment", l.DepFile,
			"-extra-invoices", fmt.Sprint(extraInvoices), "-extra-cash", fmt.Sprint(extraCash)); err != nil {
			return err
		}
		if l.URL, err = l.field(l.devchain, "rpc"); err != nil {
			return err
		}
		if l.Deployment, err = fixtures.ReadDeployment(l.DepFile); err != nil {
			return err
		}
		l.Chain, err = devchain.DialControl(ctx, l.URL)
		return err
	}()
	if err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

func (l *Lab) field(p *Proc, name string) (string, error) {
	line, err := p.Line("{", 60*time.Second)
	if err != nil {
		return "", err
	}
	var m map[string]string
	err = json.Unmarshal([]byte(line), &m)
	return m[name], err
}

// StartService launches the service process. failpoint may be empty.
func (l *Lab) StartService(failpoint string) error {
	var err error
	l.service, err = start(filepath.Join(l.dir, "service.log"), []string{"FAILPOINT=" + failpoint}, Bin("service"),
		"serve", "-db", l.DSN, "-rpc", l.URL, "-deployment", l.DepFile)
	if err != nil {
		return err
	}
	l.API, err = l.field(l.service, "api")
	return err
}

// AwaitFailpoint waits for the service to pause at the chosen failpoint.
func (l *Lab) AwaitFailpoint(name string) error {
	_, err := l.service.Line("FAILPOINT "+name, 20*time.Second)
	return err
}

// Kill sends SIGKILL and waits until the process is gone.
func (l *Lab) Kill() { l.service.end(syscall.SIGKILL) }

// Rebuild replays into a new database and returns its report and DSN.
func (l *Lab) Rebuild(ctx context.Context, batch int) (service.Report, string, error) {
	var rep service.Report
	to, err := l.PG.NewDB(ctx)
	if err != nil {
		return rep, "", err
	}
	out, err := exec.CommandContext(ctx, Bin("service"), "rebuild", "-db", l.DSN, "-to", to, "-rpc", l.URL,
		"-deployment", l.DepFile, "-batch", fmt.Sprint(batch)).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			err = fmt.Errorf("%w: %s", err, ee.Stderr)
		}
		return rep, to, err
	}
	return rep, to, json.Unmarshal(out, &rep)
}

func (l *Lab) Close() {
	l.service.end(syscall.SIGTERM)
	if l.Chain != nil {
		l.Chain.Close()
	}
	l.devchain.end(syscall.SIGTERM)
	if l.Pool != nil {
		l.Pool.Close()
	}
	os.RemoveAll(l.dir)
}

// Call sends a request as a fixture actor. Leave key empty to omit
// Idempotency-Key. Callers check HTTP status codes separately from errors.
func (l *Lab) Call(ctx context.Context, as, method, path, key string, body, into any) (int, error) {
	var rd io.Reader
	if raw, ok := body.(string); ok {
		rd = strings.NewReader(raw)
	} else if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, l.API+path, rd)
	if err != nil {
		return 0, err
	}
	if as != "" {
		req.Header.Set("Authorization", "Bearer "+fixtures.Load().Actor(as).Token)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := l.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return res.StatusCode, err
	}
	if into != nil {
		if err := json.Unmarshal(raw, into); err != nil {
			return res.StatusCode, fmt.Errorf("%s %s: %w: %s", method, path, err, raw)
		}
	}
	return res.StatusCode, nil
}

// Draft is the request body the harness sends.
type Draft struct {
	Invoice   string `json:"invoice"`
	Buyer     string `json:"buyer"`
	Seller    string `json:"seller"`
	CashCents string `json:"cashCents"`
	ExpiresAt string `json:"expiresAt"`
}

// SET042 is the acceptance fixture.
func SET042() Draft { return Draft{"INV-07", "B", "S", "100000", "2030-01-01T12:00:00Z"} }

// Answer is a View or an error body.
type Answer struct {
	service.View
	Error *struct {
		Code    string   `json:"code"`
		Message string   `json:"message"`
		Missing []string `json:"missingApprovals"`
	} `json:"error"`
}

// Decide posts a decision on the terms the actor just read.
func (l *Lab) Decide(ctx context.Context, as, id, kind, decision string) (int, Answer, error) {
	var a Answer
	if _, err := l.Call(ctx, as, "GET", "/instructions/"+id, "", nil, &a); err != nil {
		return 0, a, err
	}
	hash := a.TermsHash
	a = Answer{}
	code, err := l.Call(ctx, as, "POST", "/instructions/"+id+"/"+kind, "", map[string]string{"decision": decision, "termsHash": hash}, &a)
	return code, a, err
}

// Authorize drafts an instruction and collects all three approvals.
func (l *Lab) Authorize(ctx context.Context, key string, d Draft) (string, error) {
	var a Answer
	code, err := l.Call(ctx, "R", "POST", "/instructions", key, d, &a)
	if err != nil || code != http.StatusCreated {
		return "", fmt.Errorf("draft: status %d, error %v, %+v", code, err, a.Error)
	}
	for _, step := range [][2]string{{d.Buyer, "consents"}, {d.Seller, "consents"}, {"O", "approval"}} {
		if code, r, err := l.Decide(ctx, step[0], a.ID, step[1], "approve"); err != nil || code != http.StatusOK {
			return a.ID, fmt.Errorf("%s by %s: status %d, error %v, %+v", step[1], step[0], code, err, r.Error)
		}
	}
	return a.ID, nil
}

// AwaitState polls the API until the instruction reaches a state.
func (l *Lab) AwaitState(ctx context.Context, id, state string) (service.View, error) {
	var a Answer
	err := Wait(20*time.Second, func() (bool, error) {
		a = Answer{}
		_, err := l.Call(ctx, "O", "GET", "/instructions/"+id, "", nil, &a)
		return a.State == state, err
	})
	if err != nil {
		log, _ := os.ReadFile(filepath.Join(l.dir, "service.log"))
		err = fmt.Errorf("%s is %q, wanted %q: %w\n%s", id, a.State, state, err, log)
	}
	return a.View, err
}

// MineAndAccept seals a block with whatever is pending and finalizes it.
func (l *Lab) MineAndAccept(ctx context.Context) (uint64, error) {
	r, err := l.Chain.Mine(ctx, 1)
	if err != nil {
		return 0, err
	}
	_, err = l.Chain.Accept(ctx, r.Height)
	return r.Height, err
}

// Report waits until the service has read the requested accepted block,
// then fetches its reconciliation report. Use zero for the latest one.
func (l *Lab) Report(ctx context.Context, as string, height uint64) (service.Report, error) {
	var rep service.Report
	path := "/reconciliation"
	if height > 0 {
		path = fmt.Sprintf("/reconciliation?height=%d", height)
	}
	err := Wait(20*time.Second, func() (bool, error) {
		code, err := l.Call(ctx, as, "GET", path, "", nil, &rep)
		return code == http.StatusOK, err
	})
	return rep, err
}

// Remote connects to an API that's already running.
func Remote(url string) *Lab {
	return &Lab{API: url, http: remoteHTTP}
}

var remoteHTTP = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 64}}
