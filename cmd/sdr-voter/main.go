package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
	"github.com/ne0phaze/sdr-voter/internal/engine"
	"github.com/ne0phaze/sdr-voter/internal/telemetry"
	"github.com/ne0phaze/sdr-voter/internal/web"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "sdr-voter: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	noArgs := len(os.Args) == 1

	var (
		cfgPath      = flag.String("config", "", "Path to TOML configuration file")
		showVersion  = flag.Bool("version", false, "Print version and exit")
		webMode      = flag.Bool("web", false, "Enable embedded real-time Web GUI (auto-enabled on Windows when launched with no flags)")
		webListen    = flag.String("web-listen", "", "Web GUI listen address (default 127.0.0.1:8080; use 0.0.0.0:8080 for LAN)")
		webNoAuth    = flag.Bool("web-no-auth", false, "Disable Web GUI password authentication (not recommended on public networks)")
		noBrowser    = flag.Bool("no-browser", false, "Do not automatically open the browser in Web GUI mode")
		backend      = flag.String("backend", "", "SDR backend override: synth, file, rtl_tcp, rtlsdr")
		freqHz       = flag.Int64("freq", 0, "Center frequency in Hz (e.g. 146520000)")
		sampleRateHz = flag.Int("rate", 0, "IQ sample rate in Hz (multiple of 48000, default 240000)")
		gainDB       = flag.Float64("gain", -999, "RF gain in dB (<0 for auto)")
		ppm          = flag.Int("ppm", -999999, "Frequency correction in PPM")
		deviceIdx    = flag.Int("device", -1, "Local RTL-SDR device index")
		rtlTCPAddr   = flag.String("rtl-tcp", "", "Remote rtl_tcp server address (host:port)")
		iqFile       = flag.String("iq-file", "", "IQ file path for backend=file")
		iqFormat     = flag.String("iq-format", "", "IQ file format: cu8 or cf32")
		synthProfile = flag.String("synth-profile", "", "Synth profile: keyed_tone, steady, noise_only")
		synthCTCSS   = flag.Float64("synth-ctcss", -1, "Synth CTCSS tone frequency in Hz")
		synthSNR     = flag.Float64("synth-snr", -999, "Synth carrier SNR in dB")
		squelchMode  = flag.String("squelch-mode", "", "Squelch mode: ctcss, noise, carrier")
		ctcssHz      = flag.Float64("ctcss", -1, "Expected PL/CTCSS tone in Hz (0 = decode only)")
		audioSink    = flag.String("audio-sink", "", "Audio sink: null, wav, raw")
		audioOut     = flag.String("audio-out", "", "Audio output path (or '-' for stdout raw PCM)")
		voterEnable  = flag.Bool("voter-enable", false, "Enable AllStarLink chan_voter UDP streaming")
		voterHost    = flag.String("voter-host", "", "AllStarLink chan_voter server host/IP")
		voterPort    = flag.Int("voter-port", 0, "AllStarLink chan_voter UDP port (default 1667)")
		voterPass    = flag.String("voter-pass", "", "AllStarLink chan_voter client password")
		voterHPass   = flag.String("voter-host-pass", "", "AllStarLink chan_voter host password (optional)")
		interval     = flag.Duration("interval", 0, "Live CLI telemetry print interval (e.g. 250ms)")
		jsonOut      = flag.Bool("json", false, "Print live CLI telemetry as NDJSON lines")
		diagOut      = flag.String("diag-out", "", "Write diagnostic JSON snapshot bundle on exit")
		duration     = flag.Duration("duration", 0, "Optional run duration before clean exit (e.g. 10s)")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("sdr-voter %s\n", version)
		return nil
	}

	// Double-clicking sdr-voter.exe on Windows (no CLI args) launches the Web GUI automatically.
	autoGUI := noArgs && runtime.GOOS == "windows"
	wantWeb := autoGUI || *webMode || *webListen != ""

	var cfg config.Config
	var err error
	var saveCfgPath string
	loadedSavedConfig := false
	if *cfgPath != "" {
		cfg, err = config.LoadFile(*cfgPath)
		if err != nil {
			return err
		}
		saveCfgPath = *cfgPath
		loadedSavedConfig = true
	} else {
		cfg = config.Default()
		if wantWeb {
			loadPath, userSavePath := config.ResolveAutoConfigPath()
			saveCfgPath = userSavePath
			if loadPath != "" {
				if savedCfg, lerr := config.LoadFile(loadPath); lerr == nil {
					cfg = savedCfg
					loadedSavedConfig = true
					fmt.Fprintf(os.Stderr, "sdr-voter: loaded saved config from %s\n", loadPath)
				} else {
					fmt.Fprintf(os.Stderr, "sdr-voter: ignoring unreadable saved config %s: %v\n", loadPath, lerr)
				}
			}
		}
	}

	if autoGUI || *webMode {
		cfg.Telemetry.WebEnabled = true
	}
	if *webListen != "" {
		cfg.Telemetry.WebListen = *webListen
		cfg.Telemetry.WebEnabled = true
	}

	// Default first-run GUI sessions (when no saved/explicit config exists) to 2m Simplex
	// (146.520 MHz, 288 kSPS, noise squelch) and local RTL-SDR on Windows.
	if cfg.Telemetry.WebEnabled && !loadedSavedConfig && *freqHz == 0 && *ctcssHz < 0 {
		cfg.SDR.FrequencyHz = 146520000
		if *sampleRateHz == 0 {
			cfg.SDR.SampleRateHz = 288000
		}
		if runtime.GOOS == "windows" && *backend == "" {
			cfg.SDR.Backend = "rtlsdr"
		}
		cfg.Squelch.Mode = "noise"
		cfg.Squelch.CTCSSHz = 0.0
	}

	// Apply CLI overrides.
	if *backend != "" {
		cfg.SDR.Backend = strings.ToLower(*backend)
	}
	if *freqHz > 0 {
		cfg.SDR.FrequencyHz = *freqHz
	}
	if *sampleRateHz > 0 {
		cfg.SDR.SampleRateHz = *sampleRateHz
	}
	if *gainDB > -900 {
		cfg.SDR.GainDB = *gainDB
	}
	if *ppm > -900000 {
		cfg.SDR.PPM = *ppm
	}
	if *deviceIdx >= 0 {
		cfg.SDR.DeviceIndex = *deviceIdx
	}
	if *rtlTCPAddr != "" {
		cfg.SDR.RTLTCPAddr = *rtlTCPAddr
	}
	if *iqFile != "" {
		cfg.SDR.FilePath = *iqFile
	}
	if *iqFormat != "" {
		cfg.SDR.FileFormat = strings.ToLower(*iqFormat)
	}
	if *synthProfile != "" {
		cfg.SDR.SynthProfile = strings.ToLower(*synthProfile)
	}
	if *synthCTCSS >= 0 {
		cfg.SDR.SynthCTCSSHz = *synthCTCSS
	}
	if *synthSNR > -900 {
		cfg.SDR.SynthSNRDB = *synthSNR
	}
	if *ctcssHz >= 0 {
		cfg.Squelch.CTCSSHz = *ctcssHz
		if *ctcssHz > 0 && *squelchMode == "" {
			cfg.Squelch.Mode = "ctcss"
		}
	}
	if *squelchMode != "" {
		cfg.Squelch.Mode = strings.ToLower(*squelchMode)
	}
	if *audioSink != "" {
		cfg.Audio.Sink = strings.ToLower(*audioSink)
	}
	if *audioOut != "" {
		cfg.Audio.OutputPath = *audioOut
	}
	if *voterEnable {
		cfg.Voter.Enabled = true
	}
	if *voterHost != "" {
		cfg.Voter.Host = *voterHost
		cfg.Voter.Enabled = true
	}
	if *voterPort > 0 {
		cfg.Voter.Port = *voterPort
	}
	if *voterPass != "" {
		cfg.Voter.ClientPassword = *voterPass
	}
	if *voterHPass != "" {
		cfg.Voter.HostPassword = *voterHPass
	}
	if *interval > 0 {
		cfg.Telemetry.PrintIntervalMs = int(interval.Milliseconds())
	}

	if err := cfg.Validate(); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *duration)
		defer cancel()
	}

	eng := engine.New(version, cfg)
	defer eng.Stop()

	defer func() {
		if *diagOut != "" {
			data, derr := eng.ExportDiagnosticJSON()
			if derr == nil {
				derr = os.WriteFile(*diagOut, data, 0o644)
			}
			if derr != nil {
				fmt.Fprintf(os.Stderr, "sdr-voter: failed writing diagnostics to %q: %v\n", *diagOut, derr)
			} else {
				fmt.Fprintf(os.Stderr, "sdr-voter: wrote diagnostic bundle to %s\n", *diagOut)
			}
		}
	}()

	var webSrv *web.Server
	if cfg.Telemetry.WebEnabled {
		webSrv = web.NewServer(eng, cfg.Telemetry.WebListen)
		if saveCfgPath != "" {
			webSrv.SetConfigSavePath(saveCfgPath)
		}
		if !*webNoAuth {
			secDir := ""
			if saveCfgPath != "" {
				secDir = filepath.Dir(saveCfgPath)
			} else if uc := config.UserConfigPath(); uc != "" {
				secDir = filepath.Dir(uc)
			}
			if serr := webSrv.EnableSecurity(secDir); serr != nil {
				fmt.Fprintf(os.Stderr, "sdr-voter: warning: could not initialize persistent security store (%v); using in-memory auth\n", serr)
				_ = webSrv.EnableSecurity("")
			}
			if sec := webSrv.Security(); sec != nil && !sec.HasUsers() {
				fmt.Fprintf(os.Stderr, "sdr-voter: Web Admin setup required — create initial Admin account from LAN/Tailscale or with Setup Token: %s\n", sec.SetupToken())
			}
		}
		url, err := webSrv.Start()
		if err != nil {
			return err
		}
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = webSrv.Shutdown(shutCtx)
		}()
		fmt.Fprintf(os.Stderr, "sdr-voter %s | Web GUI listening on %s (local: %s) (Press Ctrl+C to quit)\n", version, webSrv.BoundAddr(), url)
		if !*noBrowser {
			_ = web.OpenBrowser(url)
		}
	}

	// Start receiver immediately in CLI mode, or in Web GUI mode if user passed --backend/--config.
	shouldAutostart := !cfg.Telemetry.WebEnabled || *backend != "" || *cfgPath != ""
	if shouldAutostart {
		if err := eng.Start(cfg); err != nil {
			if !cfg.Telemetry.WebEnabled {
				return err
			}
			fmt.Fprintf(os.Stderr, "sdr-voter: initial start failed (configure via Web GUI): %v\n", err)
		} else if !*jsonOut && !cfg.Telemetry.WebEnabled {
			st := eng.State()
			fmt.Fprintf(os.Stderr, "sdr-voter %s | source=%s freq=%.4f MHz rate=%d Hz squelch=%s (ctcss=%.1f Hz)\n",
				version, st.SourceName, float64(cfg.SDR.FrequencyHz)/1e6, cfg.SDR.SampleRateHz, cfg.Squelch.Mode, cfg.Squelch.CTCSSHz)
		}
	}

	// In CLI mode (no Web GUI), stream formatted or JSON status to stdout until stopped/EOF.
	if !cfg.Telemetry.WebEnabled {
		printEvery := time.Duration(cfg.Telemetry.PrintIntervalMs) * time.Millisecond
		if printEvery < 20*time.Millisecond {
			printEvery = 250 * time.Millisecond
		}
		sub, unsub := eng.Hub().Subscribe(32)
		defer unsub()

		lastPrint := time.Time{}
		poll := time.NewTicker(100 * time.Millisecond)
		defer poll.Stop()

		for {
			select {
			case <-ctx.Done():
				return nil
			case snap := <-sub:
				if lastPrint.IsZero() || snap.Timestamp.Sub(lastPrint) >= printEvery {
					lastPrint = snap.Timestamp
					if *jsonOut {
						b, _ := json.Marshal(snap)
						fmt.Println(string(b))
					} else {
						printHumanStatus(snap)
					}
				}
			case <-poll.C:
				st := eng.State()
				if !st.Running {
					if st.LastError != "" {
						return fmt.Errorf("%s", st.LastError)
					}
					return nil
				}
			}
		}
	}

	// Web GUI mode: stay alive until Ctrl+C / SIGTERM (or --duration).
	<-ctx.Done()
	return nil
}

func printHumanStatus(s telemetry.Snapshot) {
	sq := "CLOSED"
	if s.SquelchOpen {
		sq = "OPEN  "
	}
	car := "NO "
	if s.CarrierPresent {
		car = "YES"
	}
	ctcss := "  ---  "
	if s.CTCSSDetectedHz > 0 {
		mark := " "
		if s.CTCSSMatched {
			mark = "*"
		}
		ctcss = fmt.Sprintf("%5.1fHz%s", s.CTCSSDetectedHz, mark)
	}
	bars := int(s.RSSI) * 16 / 255
	meter := strings.Repeat("#", bars) + strings.Repeat(".", 16-bars)

	fmt.Printf("%s | SQL:%s | CAR:%s (%5.1f dBFS) | QUIET:%4.1f dB | CTCSS:%s (SNR %4.1f dB) | RSSI:%3d [%s]\n",
		s.Timestamp.Format("15:04:05.0"),
		sq,
		car,
		s.CarrierDBFS,
		s.QuietingDB,
		ctcss,
		s.CTCSSSNRDB,
		s.RSSI,
		meter,
	)
}
