package gps

import (
	"encoding/binary"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
)

func nmeaWithCS(body string) string {
	var cs uint8
	for i := 0; i < len(body); i++ {
		cs ^= body[i]
	}
	return "$" + body + "*" + strings.ToUpper(hexByte(cs)) + "\r\n"
}

func hexByte(b uint8) string {
	const digits = "0123456789ABCDEF"
	return string([]byte{digits[b>>4], digits[b&0x0F]})
}

func buildUBXFrame(class, id byte, payload []byte) []byte {
	frame := make([]byte, 6+len(payload)+2)
	frame[0] = 0xB5
	frame[1] = 0x62
	frame[2] = class
	frame[3] = id
	binary.LittleEndian.PutUint16(frame[4:6], uint16(len(payload)))
	copy(frame[6:], payload)
	var ckA, ckB byte
	for _, b := range frame[2 : 6+len(payload)] {
		ckA += b
		ckB += ckA
	}
	frame[6+len(payload)] = ckA
	frame[6+len(payload)+1] = ckB
	return frame
}

func buildTSIPPacket(id byte, payload []byte) []byte {
	out := []byte{0x10, id}
	for _, b := range payload {
		out = append(out, b)
		if b == 0x10 {
			out = append(out, 0x10) // DLE stuffing
		}
	}
	out = append(out, 0x10, 0x03)
	return out
}

func TestNMEADecoderAndVoterCoordFormat(t *testing.T) {
	dec := NewProtocolDecoder(ProtocolAuto)
	now := time.Now()
	var reports []FixReport
	stream := nmeaWithCS("GPRMC,123519.00,A,4807.040,N,01131.000,E,0.0,0.0,031226,0.0,E") +
		nmeaWithCS("GPGGA,123519.00,4807.040,N,01131.000,E,1,09,0.9,545.4,M,46.9,M,,") +
		"$GPRMC,123520.00,A,4807.040,N,01131.000,E,0.0,0.0,031226,0.0,E*FF\r\n" // bad checksum

	dec.Feed([]byte(stream), now, func(rep FixReport) {
		reports = append(reports, rep)
	})
	if len(reports) != 2 {
		t.Fatalf("expected 2 valid NMEA reports (bad checksum ignored), got %d", len(reports))
	}
	if !reports[0].HasUTC || reports[0].UTCTime.Year() != 2026 || reports[0].UTCTime.Hour() != 12 {
		t.Fatalf("unexpected RMC UTC: %+v", reports[0])
	}
	if !reports[1].FixValid || reports[1].Satellites != 9 || math.Abs(reports[1].HDOP-0.9) > 0.01 || math.Abs(reports[1].ElevMeters-545.4) > 0.01 {
		t.Fatalf("unexpected GGA report: %+v", reports[1])
	}
	lat, lon, elev := FormatVoterCoords(reports[1].LatDeg, reports[1].LonDeg, reports[1].ElevMeters)
	if lat != "4807.04N" || lon != "01131.00E" || elev != "545.4" {
		t.Fatalf("FormatVoterCoords = (%q, %q, %q), want (4807.04N, 01131.00E, 545.4)", lat, lon, elev)
	}
}

func TestUBXNavPVTDecoder(t *testing.T) {
	p := make([]byte, 92)
	binary.LittleEndian.PutUint16(p[4:6], 2026)
	p[6] = 12
	p[7] = 3
	p[8] = 23
	p[9] = 15
	p[10] = 30
	p[11] = 0x03 // validDate | validTime
	p[20] = 3    // 3D fix
	p[21] = 0x01 // gnssFixOK
	p[23] = 11   // 11 satellites
	lonI32 := int32(-1049903000)
	binary.LittleEndian.PutUint32(p[24:28], uint32(lonI32))           // -104.9903 deg lon
	binary.LittleEndian.PutUint32(p[28:32], uint32(int32(397392000))) // 39.7392 deg lat
	binary.LittleEndian.PutUint32(p[36:40], uint32(int32(1609300)))   // 1609.3 m
	binary.LittleEndian.PutUint16(p[76:78], 110)                      // pDOP 1.10

	dec := NewProtocolDecoder(ProtocolAuto)
	var got []FixReport
	dec.Feed(buildUBXFrame(0x01, 0x07, p), time.Now(), func(r FixReport) { got = append(got, r) })
	if len(got) != 1 {
		t.Fatalf("expected 1 UBX NAV-PVT report, got %d", len(got))
	}
	r := got[0]
	if r.Protocol != ProtocolUBX || !r.FixValid || r.Satellites != 11 || !r.HasUTC || r.UTCTime.Second() != 30 {
		t.Fatalf("unexpected UBX report: %+v", r)
	}
	if math.Abs(r.LatDeg-39.7392) > 0.001 || math.Abs(r.LonDeg-(-104.9903)) > 0.001 || math.Abs(r.ElevMeters-1609.3) > 0.2 {
		t.Fatalf("unexpected UBX position: lat=%.4f lon=%.4f elev=%.1f", r.LatDeg, r.LonDeg, r.ElevMeters)
	}
}

func TestTSIPDecoder(t *testing.T) {
	// 0x8F-AB Primary Timing Packet
	ab := make([]byte, 17)
	ab[0] = 0xAB
	binary.BigEndian.PutUint16(ab[7:9], 18) // UTC offset 18s
	ab[9] = 0x01                            // UTC time flag set
	ab[10] = 45                             // sec
	ab[11] = 16                             // min (tests DLE stuffing 0x10!)
	ab[12] = 22                             // hr
	ab[13] = 3                              // day
	ab[14] = 12                             // month
	binary.BigEndian.PutUint16(ab[15:17], 2026)

	// 0x8F-AC Supplemental Timing Packet
	ac := make([]byte, 60)
	ac[0] = 0xAC
	ac[1] = 7 // Overdetermined Clock
	ac[2] = 0 // Normal Locked
	ac[14] = 0
	binary.BigEndian.PutUint64(ac[36:44], math.Float64bits(40.0*math.Pi/180.0))
	binary.BigEndian.PutUint64(ac[44:52], math.Float64bits(-105.0*math.Pi/180.0))
	binary.BigEndian.PutUint64(ac[52:60], math.Float64bits(1650.0))

	dec := NewProtocolDecoder(ProtocolAuto)
	var got []FixReport
	stream := append(buildTSIPPacket(0x8F, ab), buildTSIPPacket(0x8F, ac)...)
	dec.Feed(stream, time.Now(), func(r FixReport) { got = append(got, r) })
	if len(got) != 2 {
		t.Fatalf("expected 2 TSIP reports, got %d", len(got))
	}
	if !got[0].HasUTC || got[0].UTCTime.Minute() != 16 || got[0].UTCTime.Second() != 45 {
		t.Fatalf("unexpected TSIP 8F-AB: %+v", got[0])
	}
	if !got[1].FixValid || got[1].InHoldover || math.Abs(got[1].LatDeg-40.0) > 0.001 || math.Abs(got[1].ElevMeters-1650.0) > 0.1 {
		t.Fatalf("unexpected TSIP 8F-AC: %+v", got[1])
	}
}

func TestRTCMLockStateMachineHoldoverStrictUnlockAnd24hEscalation(t *testing.T) {
	var anomalies []AnomalyEvent
	cfg := config.GPSConfig{
		Enabled:             true,
		SerialDevice:        "/dev/ttyACM0",
		PPSDevice:           "/dev/pps0",
		PPSFallbackSerial:   false, // strict PPS required for this test
		MinSatellites:       4,
		MaxHDOP:             5.0,
		LockAcquireSec:      3,
		HoldoverSec:         5,
		TimingOffsetMs:      -20.0,
		Anomaly24hThreshold: 2,
	}
	tr := NewTracker(cfg, func(ev AnomalyEvent) {
		anomalies = append(anomalies, ev)
	})

	t0 := time.Date(2026, 12, 3, 20, 0, 0, 0, time.UTC)

	// 1. Feed 3 consecutive valid seconds of 1PPS + Fix -> must acquire LOCKED.
	for i := 0; i < 3; i++ {
		ts := t0.Add(time.Duration(i) * time.Second)
		tr.OnPPS(PPSEvent{Sequence: uint32(i + 1), AssertTime: ts, ReceivedAt: ts})
		tr.OnFix(FixReport{
			Protocol: ProtocolNMEA, ReceivedAt: ts.Add(50 * time.Millisecond),
			HasUTC: true, UTCTime: ts, HasFix: true, FixValid: true, FixQuality: 1,
			HasSats: true, Satellites: 8, HasHDOP: true, HDOP: 1.1,
			HasPosition: true, LatDeg: 39.7392, LonDeg: -104.9903, HasElevation: true, ElevMeters: 1609.0,
		})
	}
	if st := tr.Status(); st.State != StateLocked || !tr.IsVotingAllowed() {
		t.Fatalf("expected LOCKED + voting allowed, got %+v", st)
	}
	if lat, lon, elev, ok := tr.Coordinates(); !ok || lat == "" || lon == "" || elev != "1609.0" {
		t.Fatalf("expected valid voter coords, got (%q, %q, %q, %v)", lat, lon, elev, ok)
	}

	// Verify 1PPS + TimingOffsetMs (-20 ms) timestamp discipline.
	probe := t0.Add(2*time.Second + 120*time.Millisecond)
	vts := tr.TimestampAt(probe)
	if !vts.Synced || vts.Secs != uint32(t0.Add(2*time.Second).Unix()) || vts.FracOrSeq != 100_000_000 {
		t.Fatalf("expected disciplined ts (+100ms after -20ms offset), got %+v", vts)
	}

	// 2. Simulate signal loss (no PPS/Fix) -> should enter HOLDOVER (voting still allowed briefly).
	tr.Tick(t0.Add(6 * time.Second))
	if st := tr.Status(); st.State != StateHoldover || !tr.IsVotingAllowed() {
		t.Fatalf("expected HOLDOVER with voting allowed, got %+v", st)
	}

	// 3. Holdover expires after 5s -> strict RTCM UNLOCKED (voting PAUSED).
	tr.Tick(t0.Add(12 * time.Second))
	if st := tr.Status(); st.State != StateUnlocked || tr.IsVotingAllowed() {
		t.Fatalf("expected UNLOCKED with voting disallowed, got %+v", st)
	}

	// 4. Verify rolling 24h repeated anomaly escalation fired (holdover + lock_lost >= threshold 2).
	sawLockLost := false
	sawEscalation := false
	for _, a := range anomalies {
		if a.Kind == "lock_lost" {
			sawLockLost = true
		}
		if a.Kind == "repeated_anomalies_24h" {
			sawEscalation = true
		}
	}
	if !sawLockLost || !sawEscalation {
		t.Fatalf("expected lock_lost and repeated_anomalies_24h, got %+v", anomalies)
	}

	// 5. Feed 3 clean seconds again -> automatic re-lock + lock_restored event.
	for i := 0; i < 3; i++ {
		ts := t0.Add(time.Duration(15+i) * time.Second)
		tr.OnPPS(PPSEvent{Sequence: uint32(10 + i), AssertTime: ts, ReceivedAt: ts})
		tr.OnFix(FixReport{
			Protocol: ProtocolNMEA, ReceivedAt: ts.Add(40 * time.Millisecond),
			HasUTC: true, UTCTime: ts, HasFix: true, FixValid: true, FixQuality: 1,
			HasSats: true, Satellites: 7, HasHDOP: true, HDOP: 1.3,
		})
	}
	if st := tr.Status(); st.State != StateLocked || !tr.IsVotingAllowed() {
		t.Fatalf("expected automatic re-lock, got %+v", st)
	}
}

func TestPPSSafetyFallbackToSerialUTC(t *testing.T) {
	var kinds []string
	cfg := config.GPSConfig{
		Enabled:           true,
		SerialDevice:      "/dev/ttyUSB0",
		PPSDevice:         "/dev/pps0",
		PPSFallbackSerial: true,
		MinSatellites:     4,
		LockAcquireSec:    2,
		HoldoverSec:       10,
	}
	tr := NewTracker(cfg, func(ev AnomalyEvent) {
		kinds = append(kinds, ev.Kind)
	})

	t0 := time.Date(2026, 12, 3, 21, 0, 0, 0, time.UTC)
	// No PPS pulses, only valid serial fixes -> safety fallback should allow lock AND log pps_fallback anomaly.
	for i := 0; i < 2; i++ {
		ts := t0.Add(time.Duration(i) * time.Second)
		tr.OnFix(FixReport{
			Protocol: ProtocolNMEA, ReceivedAt: ts,
			HasUTC: true, UTCTime: ts, HasFix: true, FixValid: true, FixQuality: 1,
			HasSats: true, Satellites: 8, HasHDOP: true, HDOP: 1.0,
		})
	}
	st := tr.Status()
	if st.State != StateLocked || !st.PPSFallback || !tr.IsVotingAllowed() {
		t.Fatalf("expected locked under PPS serial fallback, got %+v", st)
	}
	found := false
	for _, k := range kinds {
		if k == "pps_fallback" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected pps_fallback anomaly logged, got %v", kinds)
	}
}
