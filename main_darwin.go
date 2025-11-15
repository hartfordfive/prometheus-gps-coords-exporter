//go:build darwin

package main

import (
	"bufio"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	//"regexp"
	"flag"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/showwin/speedtest-go/speedtest"
)

var gps_host string
var gps_port int
var enableSpeedTest bool
var speedTestInterval int

var (
	parseLock sync.Mutex
	gpsGauge  = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "gps",
			Help: "Current GPS measurement reported via NMEA",
		},
		[]string{"measurement_type"},
	)

	// longitudeGauge = prometheus.NewGauge(prometheus.GaugeOpts{
	// 	Name: "gps_longitude",
	// 	Help: "Current longitude reported via NMEA",
	// })

	// altitudeGauge = prometheus.NewGauge(prometheus.GaugeOpts{
	// 	Name: "gps_altitude_meters",
	// 	Help: "Current altitude (MSL, meters) reported via NMEA",
	// })

	connectionUpload = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "connection_upload_speed_bytes",
		Help: "Upload speed in bytes/sec from Speedtest.net",
	})

	connectionDownload = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "connection_download_speed_bytes",
		Help: "Download speed in bytes/sec from Speedtest.net",
	})

	connectionPing = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "connection_ping_latency_seconds",
		Help: "Ping latency (seconds) reported by Speedtest.net",
	})
)

func runSpeedtest(speedTestInterval int) {
	client := speedtest.New()

	for {
		// Fetch user info
		_, err := client.FetchUserInfo()
		if err != nil {
			log.Println("Speedtest: failed to fetch user info:", err)
			time.Sleep(5 * time.Minute)
			continue
		}

		// Fetch servers via the client
		servers, err := client.FetchServers()
		if err != nil {
			log.Println("Speedtest: failed to fetch servers:", err)
			time.Sleep(5 * time.Minute)
			continue
		}

		// Pick target(s)
		targets, err := servers.FindServer([]int{})
		if err != nil || len(targets) == 0 {
			log.Println("Speedtest: no target servers available:", err)
			time.Sleep(5 * time.Minute)
			continue
		}

		server := targets[0]

		log.Println("Running Speedtest against server:", server)

		// Ping
		if err := server.PingTest(nil); err != nil {
			log.Println("Speedtest: ping failed:", err)
		} else {
			connectionPing.Set(server.Latency.Seconds())
		}

		// Download
		if err := server.DownloadTest(); err != nil {
			log.Println("Speedtest: download failed:", err)
		} else {
			connectionDownload.Set(float64(server.DLSpeed)) // <-- convert to float64
		}

		// Upload
		if err := server.UploadTest(); err != nil {
			log.Println("Speedtest: upload failed:", err)
		} else {
			connectionUpload.Set(float64(server.ULSpeed)) // <-- convert to float64
		}

		log.Printf(
			"Speedtest results: ping=%.3fs, download=%.2f B/s, upload=%.2f B/s",
			server.Latency.Seconds(),
			server.DLSpeed,
			server.ULSpeed,
		)

		// Wait before next test
		time.Sleep(time.Duration(speedTestInterval) * time.Minute)
	}
}

func init() {
	flag.StringVar(&gps_host, "gps-host", "localhost", "Hostname of GPS devices")
	flag.IntVar(&gps_port, "gps-port", 11010, "Port of GPS device")
	flag.BoolVar(&enableSpeedTest, "enable-speedtest", false, "Enable period speed test")
	flag.IntVar(&speedTestInterval, "speed-test-interval", 1800, "Interval of speed test in seconds")
	flag.Parse()

	prometheus.MustRegister(gpsGauge)
	//prometheus.MustRegister(longitudeGauge)
	//prometheus.MustRegister(altitudeGauge)
	if enableSpeedTest {
		prometheus.MustRegister(connectionUpload)
		prometheus.MustRegister(connectionDownload)
		prometheus.MustRegister(connectionPing)
	}
}

func parseNMEACoordinate(value, direction string) (float64, error) {
	if value == "" || direction == "" {
		return 0, fmt.Errorf("Empty coordinate or direction")
	}

	// Longitude has 3 digits for degree while latitude only has 2
	degLen := 2
	if len(value) > 5 && (direction != "N" && direction != "S") {
		degLen = 3
	}

	degPart := value[:degLen]
	minPart := value[degLen:]

	var deg, min float64
	if _, err := fmt.Sscanf(degPart, "%f", &deg); err != nil {
		return 0, err
	}
	if _, err := fmt.Sscanf(minPart, "%f", &min); err != nil {
		return 0, err
	}

	coord := deg + min/60.0
	if direction == "S" || direction == "W" {
		coord = -coord
	}

	return coord, nil
}

func parseNMEASentence(sentence string) {
	parseLock.Lock()
	defer parseLock.Unlock()

	fields := strings.Split(sentence, ",")

	switch {
	case strings.Contains(fields[0], "GPGGA"):

		// GPGGA fields:
		//  2 = lat, 3 = N/S
		//  4 = lon, 5 = E/W
		//  9 = MSL altitude
		if len(fields) < 10 {
			return
		}

		latStr, latDir := fields[2], fields[3]
		lonStr, lonDir := fields[4], fields[5]
		altStr := fields[9]

		if lat, err := parseNMEACoordinate(latStr, latDir); err == nil && !math.IsNaN(lat) {
			gpsGauge.WithLabelValues("latitude").Set(lat)
		}

		if lon, err := parseNMEACoordinate(lonStr, lonDir); err == nil && !math.IsNaN(lon) {
			gpsGauge.WithLabelValues("longitude").Set(lon)
		}

		var alt float64
		if _, err := fmt.Sscanf(altStr, "%f", &alt); err == nil {
			gpsGauge.WithLabelValues("altitude").Set(alt)
		}

	case strings.Contains(fields[0], "GPRMC"):
		// $GPRMC fields:
		//  	3 = lat, 4 = N/S
		//  	5 = lon, 6 = E/W
		if len(fields) < 7 {
			return
		}

		latStr, latDir := fields[3], fields[4]
		lonStr, lonDir := fields[5], fields[6]

		if lat, err := parseNMEACoordinate(latStr, latDir); err == nil && !math.IsNaN(lat) {
			gpsGauge.WithLabelValues("latitude").Set(lat)
		}

		if lon, err := parseNMEACoordinate(lonStr, lonDir); err == nil && !math.IsNaN(lon) {
			gpsGauge.WithLabelValues("longitude").Set(lon)
		}

	default:

		fmt.Println("Unknown coordinate type.")

	}
}

func readNMEA(host string, port int) {
	modemAddr := fmt.Sprintf("%s:%d", host, port)
	fmt.Println(modemAddr)
	for {

		log.Printf("Connecting to GPS device at %s...", modemAddr)
		conn, err := net.Dial("tcp", modemAddr)
		if err != nil {
			log.Printf("Connection error: %v — retrying in 3s", err)
			time.Sleep(3 * time.Second)
			continue
		}

		log.Println("Connected to GPS device. Reading NMEA stream.")

		reader := bufio.NewScanner(conn)
		for reader.Scan() {
			line := strings.TrimSpace(reader.Text())
			if strings.Contains(line, "GPGGA") {
				parseNMEASentence(line)
				time.Sleep(10 * time.Second)
			}
		}

		log.Printf("Disconnected from GPS device (err=%v). Retrying in 5s", reader.Err())
		conn.Close()
		time.Sleep(5 * time.Second)

	}
}

func main() {

	go readNMEA(gps_host, gps_port)
	if enableSpeedTest {
		go runSpeedtest(speedTestInterval)
	}

	http.Handle("/metrics", promhttp.Handler())
	log.Println("Prometheus exporter running on 0.0.0.0:9555/metrics")
	log.Printf("Fetching GPS coordinates at %s:%d/metrics\n", gps_host, gps_port)
	log.Fatal(http.ListenAndServe("0.0.0.0:9555", nil))
}
