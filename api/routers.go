package api

import (
	"context"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	routing "github.com/julienschmidt/httprouter"
)

// This is the unix socket file that Waziapps serve on (UIs and APIs).
// The waziapp directory is a mapped volume created by the Wazigate when running this app in a Docker container.
const waziappProxy = "/var/lib/waziapp/proxy.sock"

func setupRouter() *routing.Router {

	var router = routing.New()

	router.GET("/", HomeLink)
	router.GET("/package.json", packageJSON)

	// router.GET("/ui/*file_path", UI)
	router.GET("/ssh/*file_path", SSH)
	router.POST("/ssh/*file_path", SSH)
	router.OPTIONS("/ssh/*file_path", SSH)

	router.GET("/docs/", APIDocs)
	router.GET("/docs/:file_path", APIDocs)

	router.GET("/docker", DockerStatus)
	router.GET("/docker/:cId", DockerStatusById)
	router.POST("/docker/:cId/:action", DockerAction)
	router.PUT("/docker/:cId/:action", DockerAction)
	router.GET("/docker/:cId/logs", DockerLogs)
	router.GET("/docker/:cId/logs/:tail", DockerLogs)

	router.GET("/time", GetTime)
	router.PUT("/time", SetTime)
	router.GET("/timezones", GetTimeZones)
	router.GET("/timezone/auto", GetTimeZoneAuto) // based on IP address
	router.GET("/timezone", GetTimeZone)
	router.PUT("/timezone", SetTimeZone)
	router.POST("/timezone", SetTimeZone)

	router.GET("/usage", ResourceUsage)
	router.GET("/blackout", BlackoutEnabled)

	router.GET("/conf", GetSystemConf)
	router.POST("/conf", SetSystemConf)
	router.PUT("/conf", SetSystemConf)

	router.GET("/net", GetNetInfo)

	router.GET("/net/wifi", GetNetWiFi)
	router.POST("/net/wifi", SetNetWiFi)
	router.PUT("/net/wifi", SetNetWiFi)
	router.DELETE("/net/wifi", DeleteNetWiFi)

	router.GET("/internet", InternetAccessible)

	// router.GET("/net/wifi/scanning", NetWiFiScan)
	router.GET("/net/wifi/scan", NetWiFiScan)

	router.GET("/net/conns", NetConns)

	// router.GET("/net/wifi/ap", GetNetAP)
	router.POST("/net/wifi/ap", SetNetAP)
	router.PUT("/net/wifi/ap", SetNetAP)

	router.GET("/net/vpn", GetVPNStatus)
	router.POST("/net/vpn", PostVPN)

	router.POST("/net/wifi/mode/ap", SetNetAPMode)
	router.PUT("/net/wifi/mode/ap", SetNetAPMode)

	router.POST("/shutdown", SystemShutdown)
	router.PUT("/shutdown", SystemShutdown)
	router.POST("/reboot", SystemReboot)
	router.PUT("/reboot", SystemReboot)

	router.POST("/oled", OledWriteMessage)
	router.PUT("/oled", OledWriteMessage)

	return router
}

// ListenAndServeHTTP serves the APIs and the UI, blocking until the server
// stops. It is kept for callers that do not need to stop the server
// themselves; main() uses ListenAndServeHTTPAsync instead so it can shut it
// down gracefully.
func ListenAndServeHTTP() {

	server, err := ListenAndServeHTTPAsync()
	if err != nil {
		log.Fatal("Listen error:", err)
	}

	if err := <-server.ServeErr(); err != http.ErrServerClosed {
		log.Fatal("Server error:", err)
	}
}

// ListenAndServeHTTPAsync binds the Waziapp unix socket and starts serving in
// the background. It blocks until the host is ready, then returns the running
// server so the caller can Shutdown() it to stop gracefully.
func ListenAndServeHTTPAsync() (*HTTPServer, error) {

	// Wait for the host to come up before sending any command
	for {
		if hostReady() {
			break
		}
		log.Println("[     ] Waiting for host to become ready ...")
		time.Sleep(5 * time.Second)
	}

	cleanupSocket()
	l, err := net.Listen("unix", waziappProxy) // unix-socket for deploy mode on RPI
	//l, err := net.Listen("tcp", ":8082") // tcp for debug mode on RPI
	if err != nil {
		return nil, err
	}

	server := &HTTPServer{
		server: &http.Server{Handler: setupRouter()},
		errs:   make(chan error, 1),
	}

	log.Printf("[     ] Listening on 'unix:%s' ...", waziappProxy)
	go func() {
		server.errs <- server.server.Serve(l)
	}()

	return server, nil
}

// HTTPServer is the API/UI HTTP server together with the error channel of its
// serving goroutine.
type HTTPServer struct {
	server *http.Server
	errs   chan error
}

// ServeErr returns the channel that receives the result of Serve once the
// server stops (http.ErrServerClosed after Shutdown).
func (s *HTTPServer) ServeErr() <-chan error {
	return s.errs
}

// Shutdown gracefully stops the server, waiting for inflight requests.
func (s *HTTPServer) Shutdown(ctx context.Context) error {
	err := s.server.Shutdown(ctx)
	cleanupSocket()
	return err
}

func cleanupSocket() {
	if err := os.Remove(waziappProxy); err != nil && !os.IsNotExist(err) {
		log.Fatalln("Can not remove Waziapp proxy.sock:", err)
	}
}
