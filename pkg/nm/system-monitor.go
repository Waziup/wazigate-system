package nm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	flagFile          = "/var/lib/wazigate/unclean-shutdown.flag"
	heartbeatInterval = 30 * time.Second

	// maxBufferSize caps the in-memory offline queue. When the buffer is full
	// the oldest event is dropped so a long offline period cannot exhaust RAM.
	maxBufferSize = 500

	// flushTimeout bounds a single delivery attempt. It stays under systemd's
	// 5-second shutdown inhibit window so a dead network never stalls a clean
	// shutdown.
	flushTimeout = 4 * time.Second
)

var watchedServices = []string{
	"NetworkManager.service",
	"vpn-watchdog.timer",
	"docker.service",
	"wazigate.service",
	"ups_monitor.service",
	"wazigate-watchdog.service",
	"traffic-quota.service",
}

type TelemetryEvent struct {
	Timestamp string            `json:"timestamp"`
	Type      string            `json:"type"`
	Details   map[string]string `json:"details"`
}

// TelemetryBatch is the JSON payload POSTed to the cloud telemetry API.
type TelemetryBatch struct {
	GatewayID string           `json:"gateway_id"`
	Events    []TelemetryEvent `json:"events"`
}

type EventBuffer struct {
	mu         sync.Mutex
	events     []TelemetryEvent
	apiURL     string
	gatewayID  string
	httpClient *http.Client
}

// eventsURL returns the local gateway endpoint that receives event batches.
// Events are delivered to the gateway's own API, so no authentication token
// is needed; the device id identifies the gateway.
func eventsURL(gatewayID string) string {
	return "http://wazigate-edge/devices/" + url.PathEscape(gatewayID) + "/events"
}

// NewEventBuffer creates a telemetry buffer that delivers batches to the local
// gateway API at /devices/:device_id/events. gatewayID may be empty, in which
// case events are recorded locally but never sent. The HTTP client's timeout is
// deliberately short: Flush is called synchronously during shutdown, inside
// systemd's 5-second inhibit window.
func NewEventBuffer(gatewayID string) *EventBuffer {
	return &EventBuffer{
		apiURL:     eventsURL(gatewayID),
		gatewayID:  gatewayID,
		httpClient: &http.Client{Timeout: flushTimeout},
	}
}

func (b *EventBuffer) Record(eventType string, details map[string]string) {
	ev := TelemetryEvent{
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Type:      eventType,
		Details:   details,
	}
	b.mu.Lock()
	b.events = append(b.events, ev)
	if len(b.events) > maxBufferSize {
		// Drop the oldest event(s) to stay within the offline queue cap.
		b.events = b.events[len(b.events)-maxBufferSize:]
	}
	b.mu.Unlock()

	raw, _ := json.Marshal(ev)
	log.Printf("[EVENT] %s", string(raw))
}

// Flush sends all buffered events to the cloud API in a single batch.
//
// It is retry-safe: events are only removed from the buffer after a 2xx
// response. If the request fails or the server answers with a non-2xx status,
// the events stay queued and are retried on the next flush. The mutex is held
// only while copying the batch, so Record is never blocked by a slow request.
func (b *EventBuffer) Flush(reason string) {
	if b.apiURL == "" || b.gatewayID == "" {
		return
	}

	b.mu.Lock()
	if len(b.events) == 0 {
		b.mu.Unlock()
		return
	}
	batch := make([]TelemetryEvent, len(b.events))
	copy(batch, b.events)
	b.mu.Unlock()

	payload, err := json.Marshal(TelemetryBatch{
		GatewayID: b.gatewayID,
		Events:    batch,
	})
	if err != nil {
		log.Printf("[FLUSH RETRY] Could not marshal %d telemetry events (%s): %v", len(batch), reason, err)
		return
	}

	req, err := http.NewRequest(http.MethodPost, b.apiURL, bytes.NewReader(payload))
	if err != nil {
		log.Printf("[FLUSH RETRY] Could not build telemetry request (%s): %v", reason, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := b.httpClient.Do(req)
	if err != nil {
		log.Printf("[FLUSH RETRY] POST %s failed, keeping %d events (%s): %v", b.apiURL, len(batch), reason, err)
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.Printf("[FLUSH RETRY] POST %s returned %s, keeping %d events (%s)", b.apiURL, resp.Status, len(batch), reason)
		return
	}

	// Delivery succeeded: drop exactly the events that were sent, keeping any
	// that Record appended while the request was in flight.
	b.mu.Lock()
	if len(b.events) >= len(batch) {
		b.events = b.events[len(batch):]
	} else {
		b.events = nil
	}
	remaining := len(b.events)
	b.mu.Unlock()

	log.Printf("[FLUSH] Sent %d telemetry events (%s), %d still buffered", len(batch), reason, remaining)
}

// evaluateBootState records the boot event and reports whether the previous
// boot ended uncleanly (i.e. the shutdown flag file was still present).
func evaluateBootState(buf *EventBuffer) (unclean bool) {
	if data, err := os.ReadFile(flagFile); err == nil {
		prevBoot := strings.TrimSpace(string(data))
		buf.Record("device_boot", map[string]string{
			"status":        "up",
			"boot_type":     "unclean_power_loss",
			"previous_boot": prevBoot,
		})
		unclean = true
	} else {
		buf.Record("device_boot", map[string]string{
			"status":    "up",
			"boot_type": "clean",
		})
	}
	_ = os.WriteFile(flagFile, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0644)
	return unclean
}

func clearBootFlag() {
	_ = os.Remove(flagFile)
}
func getUnitState(conn *dbus.Conn, unitName string) (activeState, subState string, err error) {
	var unitPath dbus.ObjectPath
	systemdObj := conn.Object("org.freedesktop.systemd1", "/org/freedesktop/systemd1")
	if err := systemdObj.Call("org.freedesktop.systemd1.Manager.GetUnit", 0, unitName).Store(&unitPath); err != nil {
		return "not-found", "dead", err
	}

	unitObj := conn.Object("org.freedesktop.systemd1", unitPath)
	activeProp, err := unitObj.GetProperty("org.freedesktop.systemd1.Unit.ActiveState")
	if err != nil {
		return "unknown", "unknown", err
	}
	subProp, err := unitObj.GetProperty("org.freedesktop.systemd1.Unit.SubState")
	if err != nil {
		return activeProp.Value().(string), "unknown", err
	}
	return activeProp.Value().(string), subProp.Value().(string), nil
}
func unitNameFromPath(path dbus.ObjectPath, watched map[string]bool) (string, bool) {
	p := string(path)
	const prefix = "/org/freedesktop/systemd1/unit/"
	if !strings.HasPrefix(p, prefix) {
		return "", false
	}
	encoded := strings.TrimPrefix(p, prefix)
	decoded := strings.NewReplacer(
		"_2e", ".",
		"_2d", "-",
		"_40", "@",
		"_5f", "_",
	).Replace(encoded)
	return decoded, watched[decoded]
}
func RunSystemMonitor(ctx context.Context, buf *EventBuffer, triggerShutdown func()) {
	if evaluateBootState(buf) {
		// Unclean power loss is a critical event: push it right away so it is
		// not lost if the gateway loses power again before the next heartbeat.
		go buf.Flush("unclean_power_loss")
	}

	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		log.Printf("ERROR: Failed to connect to system D-Bus (monitor disabled): %v", err)
		return
	}
	defer conn.Close()

	var inhibitFD dbus.UnixFD
	hasInhibit := false
	err = conn.Object("org.freedesktop.login1", "/org/freedesktop/login1").
		Call("org.freedesktop.login1.Manager.Inhibit", 0,
			"shutdown",
			"wazigate-monitor",
			"Record clean shutdown and flush telemetry",
			"delay",
		).Store(&inhibitFD)
	if err == nil {
		hasInhibit = true
		defer func() {
			if hasInhibit {
				_ = syscall.Close(int(inhibitFD))
			}
		}()
	} else {
		log.Printf("Warning: could not acquire shutdown inhibit lock: %v", err)
	}

	if err := conn.Object("org.freedesktop.systemd1", "/org/freedesktop/systemd1").
		Call("org.freedesktop.systemd1.Manager.Subscribe", 0).Store(); err != nil {
		log.Printf("ERROR: Failed to subscribe to systemd D-Bus events: %v", err)
		return
	}

	_ = conn.AddMatchSignal(
		dbus.WithMatchInterface("org.freedesktop.DBus.Properties"),
		dbus.WithMatchMember("PropertiesChanged"),
		dbus.WithMatchArg(0, "org.freedesktop.systemd1.Unit"),
	)
	_ = conn.AddMatchSignal(
		dbus.WithMatchInterface("org.freedesktop.login1.Manager"),
		dbus.WithMatchMember("PrepareForShutdown"),
		dbus.WithMatchObjectPath("/org/freedesktop/login1"),
	)

	watchedMap := make(map[string]bool)
	lastKnownState := make(map[string]string)
	for _, svc := range watchedServices {
		watchedMap[svc] = true
		active, sub, _ := getUnitState(conn, svc)
		stateKey := fmt.Sprintf("%s:%s", active, sub)
		lastKnownState[svc] = stateKey
		buf.Record("service_state", map[string]string{
			"unit":         svc,
			"active_state": active,
			"sub_state":    sub,
			"trigger":      "startup_snapshot",
		})
	}

	dbusCh := make(chan *dbus.Signal, 50)
	conn.Signal(dbusCh)

	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case sig := <-dbusCh:
			if sig == nil {
				continue
			}

			if sig.Name == "org.freedesktop.login1.Manager.PrepareForShutdown" {
				if len(sig.Body) > 0 {
					if shuttingDown, ok := sig.Body[0].(bool); ok && shuttingDown {
						buf.Record("device_shutdown", map[string]string{
							"status": "down",
							"reason": "clean_shutdown",
						})
						clearBootFlag()
						buf.Flush("PrepareForShutdown")
						// Release inhibitor lock, then signal main() to stop the API server
						if hasInhibit {
							_ = syscall.Close(int(inhibitFD))
							hasInhibit = false
						}
						triggerShutdown()
						return
					}
				}
			}

			if sig.Name == "org.freedesktop.DBus.Properties.PropertiesChanged" {
				unitName, isWatched := unitNameFromPath(sig.Path, watchedMap)
				if !isWatched {
					continue
				}
				active, sub, err := getUnitState(conn, unitName)
				if err != nil {
					continue
				}
				stateKey := fmt.Sprintf("%s:%s", active, sub)
				if lastKnownState[unitName] != stateKey {
					lastKnownState[unitName] = stateKey
					buf.Record("service_state", map[string]string{
						"unit":         unitName,
						"active_state": active,
						"sub_state":    sub,
						"trigger":      "dbus_change",
					})
					if active == "failed" {
						// A watched unit failing is critical: flush immediately so the
						// failure is reported even if the device goes down soon after.
						go buf.Flush("unit_failed:" + unitName)
					}
				}
			}

		case <-ticker.C:
			uptimeBytes, _ := os.ReadFile("/proc/uptime")
			uptime := strings.Fields(string(uptimeBytes))[0]
			buf.Record("heartbeat", map[string]string{
				"status":     "up",
				"uptime_sec": uptime,
			})
			buf.Flush("heartbeat_tick")

		case <-ctx.Done():
			buf.Flush("context_canceled")
			return
		}
	}
}

// SystemMonitor is a running power/dbus monitor. Start() it before the API
// server, then call Shutdown() to block until the gateway is asked to stop and
// gracefully stop the HTTP server.
type SystemMonitor struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	buf    *EventBuffer
}

// NewSystemMonitor creates the monitor's context around the given telemetry
// buffer. Nothing is started until Start is called.
func NewSystemMonitor(buf *EventBuffer) *SystemMonitor {
	ctx, cancel := context.WithCancel(context.Background())
	return &SystemMonitor{
		ctx:    ctx,
		cancel: cancel,
		buf:    buf,
	}
}

// Start launches the D-Bus service & power monitor in its own goroutine. It
// must be called before the API server is started.
func (m *SystemMonitor) Start() {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		// triggerShutdown cancels ctx, which wakes Shutdown up below.
		RunSystemMonitor(m.ctx, m.buf, m.cancel)
	}()
}

// GracefulServer is anything that can be stopped gracefully, such as the API
// server. Using an interface here keeps package nm free of an import cycle
// with package api.
type GracefulServer interface {
	Shutdown(ctx context.Context) error
}

// Shutdown blocks until the monitor is told to stop: either an OS signal
// (SIGTERM/SIGINT) or a PrepareForShutdown D-Bus signal. It then gracefully
// shuts down srv and waits for the monitor goroutine to finish flushing.
//
// srv may be nil, in which case only the monitor is stopped.
func (m *SystemMonitor) Shutdown(srv GracefulServer) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	select {
	case s := <-sigCh:
		log.Printf("Received signal %s, shutting down...", s)
		m.cancel()
	case <-m.ctx.Done():
		log.Println("System shutdown initiated, stopping API server...")
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer shutdownCancel()
	if srv != nil {
		_ = srv.Shutdown(shutdownCtx)
	}

	m.wg.Wait()
	log.Println("Clean exit.")
}
