package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/h264reader"
)

var (
	tracksMu      sync.RWMutex
	tracks        = make(map[string][]*webrtc.TrackLocalStaticSample)
	lastKeyframes = make(map[string][]byte) // Instant-on IDR keyframe cache per station
	webrtcAPI     *webrtc.API

	internalToken = os.Getenv("INTERNAL_API_TOKEN")
	allowedHosts  = parseAllowedHosts(os.Getenv("ALLOWED_STREAM_HOSTS"))
	validIDRe     = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	validDateRe   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

const ffmpegProtocolWhitelist = "rtsp,rtsps,rtp,udp,tcp,http,https,tls"

func parseAllowedHosts(raw string) map[string]bool {
	m := make(map[string]bool)
	for _, h := range strings.Split(raw, ",") {
		h = strings.TrimSpace(strings.ToLower(h))
		if h != "" {
			m[h] = true
		}
	}
	return m
}

// 1. Unauthenticated Access Protection (Constant-Time Token Check)
func requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if internalToken == "" {
			log.Printf("[AUTH-ERR] INTERNAL_API_TOKEN is not set; rejecting request to %s", r.URL.Path)
			http.Error(w, "Server auth misconfigured", http.StatusInternalServerError)
			return
		}
		got := r.Header.Get("X-Internal-Token")
		if subtle.ConstantTimeCompare([]byte(got), []byte(internalToken)) != 1 {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// 2. SSRF & FFmpeg Flag Injection Protection
func validateStreamURL(raw string) (string, error) {
	if raw == "" || strings.HasPrefix(raw, "-") {
		return "", fmt.Errorf("invalid url")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("malformed url")
	}
	switch strings.ToLower(u.Scheme) {
	case "rtsp", "rtsps", "http", "https":
		// Allowed network schemes only (blocks file://, concat:, pipe:, etc.)
	default:
		return "", fmt.Errorf("disallowed scheme: %s", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if !allowedHosts[host] {
		return "", fmt.Errorf("host not in allowlist: %s", host)
	}
	return u.String(), nil
}

// 3. Path Traversal Protection
func safeDVRDir(streamID string) (string, error) {
	if !validIDRe.MatchString(streamID) {
		return "", fmt.Errorf("invalid stream id")
	}
	base := "/mnt/dvr"
	target := filepath.Clean(filepath.Join(base, streamID))
	if !strings.HasPrefix(target, base+string(os.PathSeparator)) {
		return "", fmt.Errorf("path escape detected")
	}
	return target, nil
}

// Automatically resolves the host's outbound LAN IP if no env var is set
func getOutboundIP() string {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return "192.168.1.39"
	}
	defer conn.Close()
	if localAddr, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		return localAddr.IP.String()
	}
	return "192.168.1.39"
}

// Notifies eufy-bridge to put the camera back to sleep when no viewers remain
func stopBridgeStream(station string, reason string) {
	bridgeURL := strings.TrimRight(os.Getenv("EUFY_BRIDGE_URL"), "/")
	if bridgeURL == "" {
		bridgeURL = "http://eufy-bridge:3070"
	}
	stopURL := fmt.Sprintf("%s/stream/%s/stop", bridgeURL, station)
	log.Printf("[BATTERY-GUARD] [%s] Stopping camera stream (%s) -> %s", station, reason, stopURL)

	req, err := http.NewRequest(http.MethodPost, stopURL, nil)
	if err != nil {
		return
	}
	if internalToken != "" {
		req.Header.Set("X-Internal-Token", internalToken)
	}

	// Clone the default transport to keep Docker DNS, Keep-Alives, and IPv4/IPv6 dual-stack routing
	customTransport := http.DefaultTransport.(*http.Transport).Clone()
	customTransport.ResponseHeaderTimeout = 45 * time.Second

	client := &http.Client{
		Timeout:   0, // Still 0 so the video stream can run infinitely
		Transport: customTransport,
	}
	resp, err := client.Do(req)
	if err == nil && resp != nil {
		resp.Body.Close()
	}
}

func main() {
	log.Println("[SYSTEM] Initializing MS-01 Media Engine (Hardened)...")
	if internalToken == "" {
		log.Println("[SYSTEM-WARN] INTERNAL_API_TOKEN is empty! All HTTP requests will be rejected until set.")
	}

	settingEngine := webrtc.SettingEngine{}

	udpPort := 8443
	if envPort := os.Getenv("UDP_PORT"); envPort != "" {
		if parsed, err := strconv.Atoi(envPort); err == nil {
			udpPort = parsed
		}
	}

	udpListener, err := net.ListenUDP("udp", &net.UDPAddr{
		IP:   net.ParseIP("::"),
		Port: udpPort,
	})
	if err != nil {
		log.Fatalf("[SYSTEM-FATAL] Failed to bind UDP port %d: %v", udpPort, err)
	}

	log.Printf("[SYSTEM] WebRTC UDP Listener bound to 0.0.0.0:%d", udpPort)
	settingEngine.SetICEUDPMux(webrtc.NewICEUDPMux(nil, udpListener))

	// Priority: PUBLIC_IP -> STREAMER_HOST_IP -> Auto-detected outbound LAN IP
	hostIP := os.Getenv("PUBLIC_IP")
	if hostIP == "" {
		hostIP = os.Getenv("STREAMER_HOST_IP")
	}
	if hostIP != "" {
		log.Printf("[SYSTEM] Setting WebRTC NAT 1to1 IP from env to: %s", hostIP)
		settingEngine.SetNAT1To1IPs([]string{hostIP}, webrtc.ICECandidateTypeHost)
	} else {
		detectedIP := getOutboundIP()
		log.Printf("[SYSTEM] No PUBLIC_IP/STREAMER_HOST_IP set, using auto-detected IP: %s", detectedIP)
		settingEngine.SetNAT1To1IPs([]string{detectedIP}, webrtc.ICECandidateTypeHost)
	}

	webrtcAPI = webrtc.NewAPI(webrtc.WithSettingEngine(settingEngine))

	// =========================================================================
	// 1. PRIMARY SECURITY CAMERA ROUTES
	// =========================================================================

	// Ground-truth active viewer count endpoint for eufy-bridge battery protection
	http.HandleFunc("/viewers", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		station := r.URL.Query().Get("station")
		tracksMu.RLock()
		count := len(tracks[station])
		tracksMu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"station":%q,"viewers":%d}`, station, count)
	}))

	http.HandleFunc("/offer", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		station := r.URL.Query().Get("station")
		viewerIP := r.URL.Query().Get("viewer_ip")
		if viewerIP == "" {
			if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
				viewerIP = strings.TrimSpace(strings.Split(xff, ",")[0])
			}
		}
		if viewerIP == "" {
			if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
				viewerIP = host
			} else {
				viewerIP = r.RemoteAddr
			}
		}

		log.Printf("[WEBRTC-OFFER] Incoming WebRTC request for station: '%s' | Viewer IP: %s", station, viewerIP)

		if station == "" {
			http.Error(w, "Missing station query param", http.StatusBadRequest)
			return
		}

		var offer webrtc.SessionDescription
		if err := json.NewDecoder(r.Body).Decode(&offer); err != nil {
			log.Printf("[WEBRTC-OFFER] [%s] Error decoding SDP offer: %v", station, err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		peerConnection, err := webrtcAPI.NewPeerConnection(webrtc.Configuration{
			ICEServers: []webrtc.ICEServer{
				{URLs: []string{"stun:stun.l.google.com:19302"}},
			},
		})
		if err != nil {
			log.Printf("[WEBRTC-OFFER] [%s] Error creating PeerConnection: %v", station, err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		videoTrack, err := webrtc.NewTrackLocalStaticSample(
			webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264},
			"video",
			"eufy-"+station,
		)
		if err != nil {
			log.Printf("[WEBRTC-OFFER] [%s] Error creating track: %v", station, err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		rtpSender, err := peerConnection.AddTrack(videoTrack)
		if err != nil {
			log.Printf("[WEBRTC-OFFER] [%s] Error adding track: %v", station, err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		go func() {
			rtcpBuf := make([]byte, 1500)
			for {
				if _, _, rtcpErr := rtpSender.Read(rtcpBuf); rtcpErr != nil {
					return
				}
			}
		}()

		tracksMu.Lock()
		tracks[station] = append(tracks[station], videoTrack)
		viewerCount := len(tracks[station])
		tracksMu.Unlock()

		log.Printf("[WEBRTC-OFFER] [%s] Track added for viewer %s. Active viewers: %d", station, viewerIP, viewerCount)

		peerConnection.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) {
			icePathInfo := fmt.Sprintf("Viewer HTTP IP: %s", viewerIP)
			if sctp := peerConnection.SCTP(); sctp != nil && sctp.Transport() != nil && sctp.Transport().ICETransport() != nil {
				if pair, err := sctp.Transport().ICETransport().GetSelectedCandidatePair(); err == nil && pair != nil {
					icePathInfo = fmt.Sprintf("Viewer HTTP IP: %s | UDP: %s:%d (%s) <-> Server UDP: %s:%d (%s)",
						viewerIP,
						pair.Remote.Address, pair.Remote.Port, pair.Remote.Typ.String(),
						pair.Local.Address, pair.Local.Port, pair.Local.Typ.String(),
					)
				}
			}

			log.Printf("[WEBRTC-ICE] [%s] State changed to: %s | %s", station, state.String(), icePathInfo)

			// Instant-On: Push cached SPS+PPS+IDR keyframe the millisecond ICE connects
			if state == webrtc.ICEConnectionStateConnected {
				tracksMu.RLock()
				cachedIDR := lastKeyframes[station]
				tracksMu.RUnlock()
				if len(cachedIDR) > 0 {
					_ = videoTrack.WriteSample(media.Sample{
						Data:     cachedIDR,
						Duration: time.Second / 15,
					})
				}
			}

			if state == webrtc.ICEConnectionStateDisconnected ||
				state == webrtc.ICEConnectionStateFailed ||
				state == webrtc.ICEConnectionStateClosed {

				tracksMu.Lock()
				activeTracks := tracks[station]
				for i, t := range activeTracks {
					if t == videoTrack {
						tracks[station] = append(activeTracks[:i], activeTracks[i+1:]...)
						break
					}
				}
				newCount := len(tracks[station])
				tracksMu.Unlock()

				log.Printf("[WEBRTC-ICE] [%s] Viewer (%s) disconnected. Remaining viewers: %d", station, viewerIP, newCount)
				_ = peerConnection.Close()

				// Battery-Guard: If no viewers remain after a 5s grace window, put camera to sleep
				if newCount == 0 {
					go func(st string) {
						time.Sleep(5 * time.Second)
						tracksMu.RLock()
						stillZero := len(tracks[st]) == 0
						tracksMu.RUnlock()
						if stillZero {
							stopBridgeStream(st, "last WebRTC viewer disconnected")
						}
					}(station)
				}
			}
		})

		if err = peerConnection.SetRemoteDescription(offer); err != nil {
			log.Printf("[WEBRTC-OFFER] [%s] Error setting remote description: %v", station, err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		answer, err := peerConnection.CreateAnswer(nil)
		if err != nil {
			log.Printf("[WEBRTC-OFFER] [%s] Error creating answer: %v", station, err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		gatherComplete := webrtc.GatheringCompletePromise(peerConnection)
		if err = peerConnection.SetLocalDescription(answer); err != nil {
			log.Printf("[WEBRTC-OFFER] [%s] Error setting local description: %v", station, err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		<-gatherComplete

		log.Printf("[WEBRTC-OFFER] [%s] Successfully negotiated WebRTC connection for %s", station, viewerIP)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(peerConnection.LocalDescription())
	}))

	http.HandleFunc("/ingest", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		station := r.URL.Query().Get("station")
		if station == "" {
			http.Error(w, "Missing station query param", http.StatusBadRequest)
			return
		}

		clientIP, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			clientIP = r.RemoteAddr
		}

		inputCodec := r.URL.Query().Get("codec")
		if inputCodec != "h264" {
			inputCodec = "hevc"
		}

		startTime := time.Now()
		lastViewerSeen := time.Now()
		log.Printf("[INGEST] [%s] Receiving stream from bridge IP %s, codec: %s. Starting ultra-low-latency FFmpeg...", station, clientIP, inputCodec)

		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()

		qsvDecoder := "hevc_qsv"
		if inputCodec == "h264" {
			qsvDecoder = "h264_qsv"
		}

		// Ultra-low-latency Intel QSV hardware pipeline
		cmd := exec.CommandContext(ctx, "ffmpeg",
			"-hide_banner",
			"-loglevel", "error",
			"-fflags", "nobuffer+fastseek+flush_packets+discardcorrupt",
			"-flags", "low_delay",
			"-flags2", "-showall",
			"-err_detect", "careful",
			"-probesize", "65536",
			"-analyzeduration", "0",
			"-init_hw_device", "vaapi=va:/dev/dri/renderD128",
			"-init_hw_device", "qsv=qs@va",
			"-filter_hw_device", "qs",
			"-hwaccel", "qsv",
			"-hwaccel_output_format", "qsv",
			"-f", inputCodec,
			"-c:v", qsvDecoder,
			"-i", "pipe:0",
			"-vf", "scale_qsv=w=1280:h=-2:format=nv12",
			"-c:v", "h264_qsv",
			"-profile:v", "baseline",
			"-preset", "veryfast",
			"-bf", "0",
			"-look_ahead", "0",
			"-async_depth", "1",
			"-b:v", "2500k",
			"-maxrate", "4000k",
			"-bufsize", "2000k",
			"-g", "30",
			"-keyint_min", "30",
			"-f", "h264",
			"pipe:1",
		)

		cmd.Stdin = r.Body
		cmd.Stderr = os.Stderr
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			log.Printf("[INGEST] [%s] StdoutPipe error: %v", station, err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		if err := cmd.Start(); err != nil {
			log.Printf("[INGEST] [%s] FFmpeg process failed to start: %v", station, err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		h264, err := h264reader.NewReader(stdout)
		if err != nil {
			log.Printf("[INGEST] [%s] H264 reader initialization error: %v", station, err)
			return
		}

		sentFirstFrame := false
		var spsCache []byte
		var ppsCache []byte
		var frameBuffer bytes.Buffer

		for {
			nal, err := h264.NextNAL()
			if err == io.EOF {
				log.Printf("[INGEST] [%s] Reached EOF from FFmpeg stdout", station)
				break
			}
			if err != nil {
				log.Printf("[INGEST] [%s] NAL read error: %v", station, err)
				break
			}

			if nal.UnitType == h264reader.NalUnitTypeSPS {
				spsCache = append([]byte{}, nal.Data...)
				continue
			}
			if nal.UnitType == h264reader.NalUnitTypePPS {
				ppsCache = append([]byte{}, nal.Data...)
				continue
			}

			isIDR := nal.UnitType == h264reader.NalUnitTypeCodedSliceIdr
			isNonIDR := nal.UnitType == h264reader.NalUnitTypeCodedSliceNonIdr

			if isIDR || isNonIDR {
				if !sentFirstFrame {
					log.Printf("[INGEST] [%s] SUCCESS: First H.264 Frame generated in %v from bridge IP %s!", station, time.Since(startTime), clientIP)
					sentFirstFrame = true
				}

				frameBuffer.Reset()

				if isIDR {
					if len(spsCache) > 0 {
						frameBuffer.Write([]byte{0x00, 0x00, 0x00, 0x01})
						frameBuffer.Write(spsCache)
					}
					if len(ppsCache) > 0 {
						frameBuffer.Write([]byte{0x00, 0x00, 0x00, 0x01})
						frameBuffer.Write(ppsCache)
					}
				}

				frameBuffer.Write([]byte{0x00, 0x00, 0x00, 0x01})
				frameBuffer.Write(nal.Data)

				payload := append([]byte{}, frameBuffer.Bytes()...)
				duration := time.Second / 15

				tracksMu.Lock()
				if isIDR {
					lastKeyframes[station] = payload
				}
				activeTracks := append([]*webrtc.TrackLocalStaticSample{}, tracks[station]...)
				tracksMu.Unlock()

				// Dead-man's switch: abort ingest if 0 viewers are connected for >15 seconds
				if len(activeTracks) == 0 {
					if time.Since(lastViewerSeen) > 15*time.Second {
						log.Printf("[BATTERY-GUARD] [%s] 0 active WebRTC viewers for >15s during ingest. Terminating FFmpeg & stopping camera.", station)
						cancel()
						go stopBridgeStream(station, "0 active viewers during ingest")
						break
					}
				} else {
					lastViewerSeen = time.Now()
				}

				for _, track := range activeTracks {
					_ = track.WriteSample(media.Sample{Data: payload, Duration: duration})
				}
			}
		}

		err = cmd.Wait()
		if err != nil && ctx.Err() == nil {
			log.Printf("[INGEST] [%s] FFmpeg exited with error: %v", station, err)
		} else {
			log.Printf("[INGEST] [%s] FFmpeg stream ended cleanly", station)
		}
		w.WriteHeader(http.StatusOK)
	}))

	// =========================================================================
	// 2. EXPANDED MEDIA ENGINE ROUTES (HARDENED)
	// =========================================================================

	http.HandleFunc("/snapshot", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		streamURL, err := validateStreamURL(r.URL.Query().Get("url"))
		if err != nil {
			http.Error(w, "Invalid stream URL", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "image/jpeg")
		cmd := exec.CommandContext(r.Context(), "ffmpeg",
			"-hide_banner", "-loglevel", "error",
			"-protocol_whitelist", ffmpegProtocolWhitelist,
			"-i", streamURL,
			"-vframes", "1",
			"-q:v", "2",
			"-f", "image2",
			"pipe:1",
		)

		var stderrBuf bytes.Buffer
		cmd.Stdout = w
		cmd.Stderr = &stderrBuf

		if err := cmd.Run(); err != nil {
			log.Printf("[SNAPSHOT] FFmpeg execution failed: %v | %s", err, stderrBuf.String())
		}
	}))

	http.HandleFunc("/archive", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		streamID := r.URL.Query().Get("id")
		outDir, err := safeDVRDir(streamID)
		if err != nil {
			http.Error(w, "Invalid id parameter", http.StatusBadRequest)
			return
		}

		_ = os.MkdirAll(outDir, 0755)
		outPath := filepath.Join(outDir, "index.m3u8")

		cmd := exec.CommandContext(r.Context(), "ffmpeg",
			"-hide_banner", "-loglevel", "error",
			"-i", "pipe:0",
			"-c:v", "h264_qsv",
			"-preset", "veryfast",
			"-f", "hls",
			"-hls_time", "10",
			"-hls_list_size", "100",
			"-hls_flags", "delete_segments",
			outPath,
		)
		cmd.Stdin = r.Body

		go func() {
			var stderrBuf bytes.Buffer
			cmd.Stderr = &stderrBuf
			if err := cmd.Run(); err != nil {
				log.Printf("[ARCHIVE] [%s] Error: %v | %s", streamID, err, stderrBuf.String())
			}
		}()

		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "Archiving started for %s", streamID)
	}))

	http.HandleFunc("/transcode", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		streamURL, err := validateStreamURL(r.URL.Query().Get("url"))
		if err != nil {
			http.Error(w, "Invalid stream URL", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "video/mp4")
		cmd := exec.CommandContext(r.Context(), "ffmpeg",
			"-hide_banner", "-loglevel", "error",
			"-fflags", "nobuffer+fastseek+flush_packets+discardcorrupt",
			"-flags", "low_delay",
			"-flags2", "-showall",
			"-err_detect", "careful",
			"-init_hw_device", "vaapi=va:/dev/dri/renderD128",
			"-init_hw_device", "qsv=qs@va",
			"-filter_hw_device", "qs",
			"-hwaccel", "qsv",
			"-hwaccel_output_format", "qsv",
			"-c:v", "h264_qsv",
			"-protocol_whitelist", ffmpegProtocolWhitelist,
			"-i", streamURL,
			"-vf", "scale_qsv=w=1280:h=-1",
			"-c:v", "h264_qsv",
			"-b:v", "2000k",
			"-c:a", "aac",
			"-f", "mp4",
			"-movflags", "frag_keyframe+empty_moov+default_base_moof",
			"pipe:1",
		)

		var stderrBuf bytes.Buffer
		cmd.Stdout = w
		cmd.Stderr = &stderrBuf
		_ = cmd.Run()
	}))

	http.HandleFunc("/timelapse", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		dateStr := r.URL.Query().Get("date")
		if !validDateRe.MatchString(dateStr) {
			http.Error(w, "Invalid date parameter (expected YYYY-MM-DD)", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "video/mp4")
		inputPath := fmt.Sprintf("/mnt/dvr/camera1/%s_*.ts", dateStr)

		cmd := exec.CommandContext(r.Context(), "ffmpeg",
			"-hide_banner", "-loglevel", "error",
			"-pattern_type", "glob",
			"-i", inputPath,
			"-filter:v", "setpts=0.02*PTS",
			"-an",
			"-c:v", "h264_qsv",
			"-f", "mp4",
			"-movflags", "frag_keyframe+empty_moov",
			"pipe:1",
		)

		var stderrBuf bytes.Buffer
		cmd.Stdout = w
		cmd.Stderr = &stderrBuf
		_ = cmd.Run()
	}))

	http.HandleFunc("/transcribe", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		streamURL, err := validateStreamURL(r.URL.Query().Get("url"))
		if err != nil {
			http.Error(w, "Invalid stream URL", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "audio/wav")
		cmd := exec.CommandContext(r.Context(), "ffmpeg",
			"-hide_banner", "-loglevel", "error",
			"-protocol_whitelist", ffmpegProtocolWhitelist,
			"-i", streamURL,
			"-vn",
			"-acodec", "pcm_s16le",
			"-ar", "16000",
			"-ac", "1",
			"-f", "wav",
			"pipe:1",
		)

		var stderrBuf bytes.Buffer
		cmd.Stdout = w
		cmd.Stderr = &stderrBuf
		_ = cmd.Run()
	}))

	http.HandleFunc("/transcode-webrtc", requireAuth(handleWebRTC))

	httpPort := os.Getenv("HTTP_PORT")
	if httpPort == "" {
		httpPort = "8080"
	}
	log.Printf("[SYSTEM] HTTP routing initialized. Listening on :%s", httpPort)
	log.Fatal(http.ListenAndServe(":"+httpPort, nil))
}

func handleWebRTC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	streamURL, err := validateStreamURL(r.URL.Query().Get("url"))
	if err != nil {
		http.Error(w, "Invalid 'url' query parameter", http.StatusBadRequest)
		return
	}

	var offer webrtc.SessionDescription
	if err := json.NewDecoder(r.Body).Decode(&offer); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	peerConnection, err := webrtcAPI.NewPeerConnection(webrtc.Configuration{
		ICEServers: []webrtc.ICEServer{
			{URLs: []string{"stun:stun.l.google.com:19302"}},
		},
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	videoTrack, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264},
		"video",
		"ms01-qsv-stream",
	)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	rtpSender, err := peerConnection.AddTrack(videoTrack)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	go func() {
		rtcpBuf := make([]byte, 1500)
		for {
			if _, _, rtcpErr := rtpSender.Read(rtcpBuf); rtcpErr != nil {
				return
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())

	peerConnection.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) {
		log.Printf("[WEBRTC] ICE State changed: %s", state.String())
		if state == webrtc.ICEConnectionStateConnected {
			go streamQSVToWebRTC(ctx, streamURL, videoTrack)
		}
		if state == webrtc.ICEConnectionStateDisconnected ||
			state == webrtc.ICEConnectionStateFailed ||
			state == webrtc.ICEConnectionStateClosed {
			cancel()
			_ = peerConnection.Close()
		}
	})

	if err := peerConnection.SetRemoteDescription(offer); err != nil {
		cancel()
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	answer, err := peerConnection.CreateAnswer(nil)
	if err != nil {
		cancel()
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	gatherComplete := webrtc.GatheringCompletePromise(peerConnection)
	if err := peerConnection.SetLocalDescription(answer); err != nil {
		cancel()
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	<-gatherComplete

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(*peerConnection.LocalDescription())
}

func streamQSVToWebRTC(ctx context.Context, streamURL string, videoTrack *webrtc.TrackLocalStaticSample) {
	log.Printf("[WEBRTC-QSV] Starting real-time QSV pipeline for: %s", streamURL)

	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error",
		"-re",
		"-init_hw_device", "vaapi=va:/dev/dri/renderD128",
		"-init_hw_device", "qsv=qs@va",
		"-filter_hw_device", "qs",
		"-hwaccel", "qsv",
		"-hwaccel_output_format", "qsv",
		"-c:v", "h264_qsv",
		"-protocol_whitelist", ffmpegProtocolWhitelist,
		"-i", streamURL,
		"-vf", "scale_qsv=w=1280:h=-1",
		"-c:v", "h264_qsv",
		"-profile:v", "baseline",
		"-bf", "0",
		"-g", "30",
		"-r", "30",
		"-b:v", "2000k",
		"-an",
		"-f", "h264",
		"pipe:1",
	)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		log.Printf("[WEBRTC-QSV] Pipe error: %v", err)
		return
	}

	if err := cmd.Start(); err != nil {
		log.Printf("[WEBRTC-QSV] FFmpeg start error: %v", err)
		return
	}

	h264, err := h264reader.NewReader(stdout)
	if err != nil {
		log.Printf("[WEBRTC-QSV] H264Reader error: %v", err)
		return
	}

	frameDuration := time.Second / 30
	ticker := time.NewTicker(frameDuration)
	defer ticker.Stop()

	var frameBuffer bytes.Buffer

	for {
		select {
		case <-ctx.Done():
			log.Printf("[WEBRTC-QSV] Stopping QSV WebRTC stream")
			return
		default:
			nal, err := h264.NextNAL()
			if err == io.EOF {
				return
			}
			if err != nil {
				log.Printf("[WEBRTC-QSV] NAL read error: %v", err)
				return
			}

			frameBuffer.Write([]byte{0x00, 0x00, 0x00, 0x01})
			frameBuffer.Write(nal.Data)

			if nal.UnitType == h264reader.NalUnitTypeCodedSliceIdr ||
				nal.UnitType == h264reader.NalUnitTypeCodedSliceNonIdr {

				<-ticker.C
				_ = videoTrack.WriteSample(media.Sample{
					Data:     frameBuffer.Bytes(),
					Duration: frameDuration,
				})
				frameBuffer.Reset()
			}
		}
	}
}