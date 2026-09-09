package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type probe interface {
	Check(context.Context, int) (bool, error)
}

type config struct {
	listenPort  int
	targetPort  int
	method      string
	interval    time.Duration
	metricsAddr string
}

type metricsBundle struct {
	connections *prometheus.CounterVec
	portUp      prometheus.Gauge
}

func newMetricsBundle() *metricsBundle {
	connections := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "healthcheck_proxy",
			Name:      "connections_total",
			Help:      "Total number of accepted TCP connections by source IP.",
		},
		[]string{"source"},
	)

	portUp := prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "healthcheck_proxy",
		Name:      "monitored_port_up",
		Help:      "Current availability of the monitored port (1=up, 0=down).",
	})

	prometheus.MustRegister(connections, portUp)

	return &metricsBundle{
		connections: connections,
		portUp:      portUp,
	}
}

func main() {
	cfg := parseFlags()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	var metrics *metricsBundle
	if cfg.metricsAddr != "" {
		metrics = newMetricsBundle()
		go serveMetrics(ctx, cfg.metricsAddr)
	}

	p, probeDesc, err := resolveProbe(cfg.method)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialize probe: %v\n", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "using %s\n", probeDesc)

	ctrl := &controller{
		cfg:     cfg,
		probe:   p,
		metrics: metrics,
	}

	if err := ctrl.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "shutdown due to error: %v\n", err)
		os.Exit(1)
	}
}

func serveMetrics(ctx context.Context, addr string) {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())

	srv := &http.Server{
		Addr:    addr,
		Handler: mux,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(os.Stderr, "metrics server error: %v\n", err)
	}
}

func parseFlags() config {
	listenPort := flag.Int("listen-port", 0, "TCP port exposed to the load balancer")
	targetPort := flag.Int("target-port", 0, "Local TCP port to monitor on 127.0.0.1")
	method := flag.String("method", "auto", "Probe method: auto, command, connect")
	interval := flag.Duration("interval", 5*time.Second, "Frequency of port checks (e.g. 2s, 1m)")
	metricsAddr := flag.String("metrics-addr", "", "Address for Prometheus metrics listener (unset to disable)")
	flag.Parse()

	if *listenPort <= 0 || *listenPort > 65535 {
		fmt.Fprintln(os.Stderr, "listen-port must be a valid TCP port")
		os.Exit(1)
	}
	if *targetPort <= 0 || *targetPort > 65535 {
		fmt.Fprintln(os.Stderr, "target-port must be a valid TCP port")
		os.Exit(1)
	}
	if *interval <= 0 {
		fmt.Fprintln(os.Stderr, "interval must be greater than zero")
		os.Exit(1)
	}

	return config{
		listenPort:  *listenPort,
		targetPort:  *targetPort,
		method:      strings.ToLower(*method),
		interval:    *interval,
		metricsAddr: *metricsAddr,
	}
}

type controller struct {
	cfg            config
	probe          probe
	mu             sync.Mutex
	listener       net.Listener
	listenerCancel context.CancelFunc
	stateKnown     bool
	currentUp      bool
	metrics        *metricsBundle
}

func (c *controller) Run(ctx context.Context) error {
	ticker := time.NewTicker(c.cfg.interval)
	defer ticker.Stop()
	defer c.closeListener()

	if err := c.evaluate(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "initial probe failed: %v\n", err)
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := c.evaluate(ctx); err != nil {
				fmt.Fprintf(os.Stderr, "probe error: %v\n", err)
			}
		}
	}
}

func (c *controller) evaluate(ctx context.Context) error {
	up, err := c.probe.Check(ctx, c.cfg.targetPort)
	if err != nil {
		return err
	}
	return c.applyState(ctx, up)
}

func (c *controller) applyState(ctx context.Context, up bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.metrics != nil {
		if up {
			c.metrics.portUp.Set(1)
		} else {
			c.metrics.portUp.Set(0)
		}
	}

	if up {
		if err := c.openListenerLocked(ctx); err != nil {
			return fmt.Errorf("opening proxy listener: %w", err)
		}
	} else {
		c.closeListenerLocked()
	}

	if c.stateKnown && c.currentUp == up {
		return nil
	}

	c.currentUp = up
	c.stateKnown = true

	status := "DOWN"
	extra := ""
	if up {
		status = "UP"
		extra = fmt.Sprintf("; proxy listening on %d", c.cfg.listenPort)
	}
	fmt.Printf("%s monitored port %d is %s%s\n",
		time.Now().Format(time.RFC3339),
		c.cfg.targetPort,
		status,
		extra,
	)

	return nil
}

func (c *controller) openListenerLocked(ctx context.Context) error {
	if c.listener != nil {
		return nil
	}
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", c.cfg.listenPort))
	if err != nil {
		return err
	}
	lCtx, cancel := context.WithCancel(ctx)
	c.listener = ln
	c.listenerCancel = cancel
	go c.acceptLoop(lCtx, ln)
	return nil
}

func (c *controller) closeListener() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeListenerLocked()
}

// discardListener tears down ln if it is still the active listener, so a later
// probe cycle reopens it.
func (c *controller) discardListener(ln net.Listener) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.listener != ln {
		return
	}
	c.closeListenerLocked()
}

func (c *controller) closeListenerLocked() {
	if c.listener == nil {
		return
	}
	if c.listenerCancel != nil {
		c.listenerCancel()
	}
	_ = c.listener.Close()
	c.listener = nil
	c.listenerCancel = nil
}

func (c *controller) acceptLoop(ctx context.Context, ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
			}
			if ne, ok := err.(net.Error); ok && ne.Temporary() {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			fmt.Fprintf(os.Stderr, "accept error on port %d: %v\n", c.cfg.listenPort, err)
			c.discardListener(ln)
			return
		}
		c.trackConnection(conn)
		go c.handleConn(conn)
	}
}

func (c *controller) trackConnection(conn net.Conn) {
	if c.metrics == nil {
		return
	}
	source := remoteHost(conn.RemoteAddr())
	c.metrics.connections.WithLabelValues(source).Inc()
}

func (c *controller) handleConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	_, _ = io.Copy(io.Discard, conn)
}

func remoteHost(addr net.Addr) string {
	if addr == nil {
		return "unknown"
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String()
	}
	return host
}

func resolveProbe(method string) (probe, string, error) {
	switch method {
	case "command":
		p, name, err := buildCommandProbe()
		if err != nil {
			return nil, "", err
		}
		return p, fmt.Sprintf("command probe (%s)", name), nil
	case "connect":
		return &connectProbe{}, "TCP dial probe", nil
	case "auto":
		if p, name, err := buildCommandProbe(); err == nil {
			return p, fmt.Sprintf("command probe (%s)", name), nil
		} else {
			fmt.Fprintf(os.Stderr, "command probe unavailable (%v); falling back to TCP dial probe\n", err)
		}
		return &connectProbe{}, "TCP dial probe", nil
	default:
		return nil, "", fmt.Errorf("unknown method %q", method)
	}
}

type connectProbe struct{}

func (connectProbe) Check(ctx context.Context, port int) (bool, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	dialCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	conn, err := (&net.Dialer{}).DialContext(dialCtx, "tcp", addr)
	if err != nil {
		return false, nil
	}
	conn.Close()
	return true, nil
}

type commandProbe struct {
	name      string
	args      func(int) []string
	interpret func(int, []byte) (bool, error)
}

func (p *commandProbe) Check(ctx context.Context, port int) (bool, error) {
	args := p.args(port)
	cmd := exec.CommandContext(ctx, p.name, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(bytes.TrimSpace(output)) == 0 {
			return false, nil
		}
		return false, fmt.Errorf("%s %s failed: %w", p.name, strings.Join(args, " "), err)
	}
	return p.interpret(port, output)
}

func buildCommandProbe() (probe, string, error) {
	var constructors []func() (*commandProbe, error)

	switch runtime.GOOS {
	case "linux":
		constructors = []func() (*commandProbe, error){
			newSSProbe,
			newNetstatProbe,
			newLsofProbe,
		}
	case "darwin":
		constructors = []func() (*commandProbe, error){
			newLsofProbe,
			newNetstatProbe,
		}
	case "windows":
		constructors = []func() (*commandProbe, error){
			newNetstatProbe,
		}
	default:
		constructors = []func() (*commandProbe, error){
			newSSProbe,
			newNetstatProbe,
			newLsofProbe,
		}
	}

	var errs []string
	for _, ctor := range constructors {
		if probe, err := ctor(); err == nil {
			return probe, probe.name, nil
		} else {
			errs = append(errs, err.Error())
		}
	}

	return nil, "", fmt.Errorf("no command probe available: %s", strings.Join(errs, "; "))
}

func newSSProbe() (*commandProbe, error) {
	if _, err := exec.LookPath("ss"); err != nil {
		return nil, err
	}
	return &commandProbe{
		name: "ss",
		args: func(port int) []string {
			return []string{"-H", "-ltn", fmt.Sprintf("sport = :%d", port)}
		},
		interpret: func(_ int, output []byte) (bool, error) {
			return len(bytes.TrimSpace(output)) > 0, nil
		},
	}, nil
}

func newLsofProbe() (*commandProbe, error) {
	if runtime.GOOS == "windows" {
		return nil, errors.New("lsof not supported on windows")
	}
	if _, err := exec.LookPath("lsof"); err != nil {
		return nil, err
	}
	return &commandProbe{
		name: "lsof",
		args: func(port int) []string {
			return []string{"-nP", fmt.Sprintf("-iTCP:%d", port), "-sTCP:LISTEN"}
		},
		interpret: func(_ int, output []byte) (bool, error) {
			return len(bytes.TrimSpace(output)) > 0, nil
		},
	}, nil
}

func newNetstatProbe() (*commandProbe, error) {
	if _, err := exec.LookPath("netstat"); err != nil {
		return nil, err
	}
	return &commandProbe{
		name: "netstat",
		args: func(port int) []string {
			if runtime.GOOS == "windows" {
				return []string{"-na"}
			}
			return []string{"-an"}
		},
		interpret: func(port int, output []byte) (bool, error) {
			lines := strings.Split(string(output), "\n")
			for _, line := range lines {
				if !strings.Contains(strings.ToUpper(line), "LISTEN") {
					continue
				}
				if portInLine(line, port) {
					return true, nil
				}
			}
			return false, nil
		},
	}, nil
}

func portInLine(line string, port int) bool {
	colon := fmt.Sprintf(":%d", port)
	dot := fmt.Sprintf(".%d", port)
	for _, field := range strings.Fields(line) {
		if strings.HasSuffix(field, colon) || strings.HasSuffix(field, dot) {
			return true
		}
	}
	return false
}
