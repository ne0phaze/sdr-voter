package gps

import (
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Protocol constants for common hardware GPS receivers.
const (
	ProtocolAuto = "auto"
	ProtocolNMEA = "nmea"
	ProtocolUBX  = "ubx"
	ProtocolTSIP = "tsip"
)

// gpsEpoch is 1980-01-06 00:00:00 UTC (GPS Week 0).
var gpsEpoch = time.Date(1980, 1, 6, 0, 0, 0, 0, time.UTC)

// FixReport is a normalized time + navigation fix update emitted by NMEA 0183,
// u-blox UBX, or Trimble TSIP decoders.
type FixReport struct {
	Protocol     string    // "nmea", "ubx", "tsip"
	Sentence     string    // e.g. "RMC", "GGA", "NAV-PVT", "TSIP-8FAB"
	ReceivedAt   time.Time // Local monotonic receive time
	HasUTC       bool
	UTCTime      time.Time
	HasFix       bool
	FixValid     bool
	FixQuality   int // 0=invalid, 1=GPS, 2=DGPS, 4/5=RTK, etc.
	HasSats      bool
	Satellites   int
	HasHDOP      bool
	HDOP         float64
	HasPosition  bool
	LatDeg       float64
	LonDeg       float64
	HasElevation bool
	ElevMeters   float64
	HasHoldover  bool // TSIP supplemental packet disciplining/holdover status
	InHoldover   bool
	ReceiverMode string
}

// FormatVoterCoords converts decimal degrees + meters elevation to the exact
// AllStarLink chan_voter Payload Type 2 ASCII format:
//
//	lat:  DDMM.MMH   (e.g. "4807.04N")
//	lon:  DDDMM.MMH  (e.g. "01131.00E")
//	elev: meters     (e.g. "545.4")
func FormatVoterCoords(latDeg, lonDeg, elevM float64) (lat, lon, elev string) {
	latH := 'N'
	if latDeg < 0 {
		latH = 'S'
		latDeg = -latDeg
	}
	latD := int(math.Floor(latDeg))
	latM := (latDeg - float64(latD)) * 60.0
	if latM >= 59.995 {
		latD++
		latM = 0
	}
	lat = fmt.Sprintf("%02d%05.2f%c", latD, latM, latH)

	lonH := 'E'
	if lonDeg < 0 {
		lonH = 'W'
		lonDeg = -lonDeg
	}
	lonD := int(math.Floor(lonDeg))
	lonM := (lonDeg - float64(lonD)) * 60.0
	if lonM >= 59.995 {
		lonD++
		lonM = 0
	}
	lon = fmt.Sprintf("%03d%05.2f%c", lonD, lonM, lonH)
	elev = fmt.Sprintf("%.1f", elevM)
	return lat, lon, elev
}

// ProtocolDecoder demultiplexes a raw serial byte stream into FixReports
// for NMEA 0183, u-blox UBX, and Trimble TSIP (auto-detected or explicitly locked).
type ProtocolDecoder struct {
	mode string

	// NMEA line accumulator
	nmeaBuf []byte
	inNMEA  bool

	// UBX binary accumulator (0xB5 0x62 class id lenL lenH payload... ckA ckB)
	ubxState int
	ubxClass byte
	ubxID    byte
	ubxLen   int
	ubxBuf   []byte
	ubxCKA   byte
	ubxCKB   byte

	// TSIP binary accumulator (0x10 id <DLE-stuffed bytes> 0x10 0x03)
	inTSIP  bool
	tsipDLE bool
	tsipBuf []byte

	// Cached UTC date for NMEA GGA sentences that carry time without date
	lastDateY int
	lastDateM time.Month
	lastDateD int

	// Cached GPS-UTC leap seconds for TSIP (default 18s since 2017)
	tsipUTCOffsetSec int
}

// NewProtocolDecoder creates a stream decoder in "auto", "nmea", "ubx", or "tsip" mode.
func NewProtocolDecoder(mode string) *ProtocolDecoder {
	m := strings.ToLower(strings.TrimSpace(mode))
	switch m {
	case ProtocolNMEA, ProtocolUBX, ProtocolTSIP:
	default:
		m = ProtocolAuto
	}
	return &ProtocolDecoder{
		mode:             m,
		nmeaBuf:          make([]byte, 0, 128),
		ubxBuf:           make([]byte, 0, 128),
		tsipBuf:          make([]byte, 0, 128),
		tsipUTCOffsetSec: 18,
	}
}

// Feed consumes a chunk of raw serial bytes and invokes emit for each valid FixReport.
func (d *ProtocolDecoder) Feed(data []byte, now time.Time, emit func(FixReport)) {
	allowNMEA := d.mode == ProtocolAuto || d.mode == ProtocolNMEA
	allowUBX := d.mode == ProtocolAuto || d.mode == ProtocolUBX
	allowTSIP := d.mode == ProtocolAuto || d.mode == ProtocolTSIP

	for _, b := range data {
		if allowNMEA {
			d.feedNMEA(b, now, emit)
		}
		if allowUBX {
			d.feedUBX(b, now, emit)
		}
		if allowTSIP {
			d.feedTSIP(b, now, emit)
		}
	}
}

// --- NMEA 0183 ---

func (d *ProtocolDecoder) feedNMEA(b byte, now time.Time, emit func(FixReport)) {
	if b == '$' {
		d.inNMEA = true
		d.nmeaBuf = d.nmeaBuf[:0]
		d.nmeaBuf = append(d.nmeaBuf, b)
		return
	}
	if !d.inNMEA {
		return
	}
	if b == '\r' || b == '\n' {
		d.inNMEA = false
		if len(d.nmeaBuf) >= 9 {
			if rep, ok := d.parseNMEA(string(d.nmeaBuf), now); ok {
				emit(rep)
			}
		}
		d.nmeaBuf = d.nmeaBuf[:0]
		return
	}
	if len(d.nmeaBuf) > 120 || b < 0x20 || b > 0x7E {
		d.inNMEA = false
		d.nmeaBuf = d.nmeaBuf[:0]
		return
	}
	d.nmeaBuf = append(d.nmeaBuf, b)
}

// ParseNMEASentence validates XOR checksum and decodes RMC, GGA, GSA, or ZDA sentences.
func ParseNMEASentence(line string, now time.Time) (FixReport, bool) {
	dec := NewProtocolDecoder(ProtocolNMEA)
	return dec.parseNMEA(strings.TrimSpace(line), now)
}

func (d *ProtocolDecoder) parseNMEA(line string, now time.Time) (FixReport, bool) {
	if !strings.HasPrefix(line, "$") {
		return FixReport{}, false
	}
	star := strings.LastIndexByte(line, '*')
	if star < 6 || star+3 > len(line) {
		return FixReport{}, false
	}
	body := line[1:star]
	wantHex := line[star+1 : star+3]
	wantCS, err := strconv.ParseUint(wantHex, 16, 8)
	if err != nil {
		return FixReport{}, false
	}
	var calc uint8
	for i := 0; i < len(body); i++ {
		calc ^= body[i]
	}
	if calc != uint8(wantCS) {
		return FixReport{}, false
	}

	fields := strings.Split(body, ",")
	if len(fields) < 2 || len(fields[0]) < 5 {
		return FixReport{}, false
	}
	sentence := strings.ToUpper(fields[0][len(fields[0])-3:])

	switch sentence {
	case "RMC":
		// $GPRMC,hhmmss.ss,A,llll.ll,a,yyyyy.yy,a,x.x,x.x,ddmmyy,...
		if len(fields) < 10 {
			return FixReport{}, false
		}
		rep := FixReport{
			Protocol:   ProtocolNMEA,
			Sentence:   "RMC",
			ReceivedAt: now,
			HasFix:     true,
		}
		status := strings.ToUpper(fields[2])
		rep.FixValid = (status == "A")
		if rep.FixValid {
			rep.FixQuality = 1
		}
		if t, ok := parseNMEATimeDate(fields[1], fields[9]); ok {
			rep.HasUTC = true
			rep.UTCTime = t
			d.lastDateY, d.lastDateM, d.lastDateD = t.Date()
		}
		if lat, ok1 := parseNMEACoord(fields[3], fields[4], false); ok1 {
			if lon, ok2 := parseNMEACoord(fields[5], fields[6], true); ok2 {
				rep.HasPosition = true
				rep.LatDeg = lat
				rep.LonDeg = lon
			}
		}
		return rep, true

	case "GGA":
		// $GPGGA,hhmmss.ss,llll.ll,a,yyyyy.yy,a,q,numSV,hdop,alt,M,...
		if len(fields) < 10 {
			return FixReport{}, false
		}
		rep := FixReport{
			Protocol:   ProtocolNMEA,
			Sentence:   "GGA",
			ReceivedAt: now,
			HasFix:     true,
		}
		if q, err := strconv.Atoi(fields[6]); err == nil {
			rep.FixQuality = q
			rep.FixValid = q >= 1
		}
		if sats, err := strconv.Atoi(fields[7]); err == nil {
			rep.HasSats = true
			rep.Satellites = sats
		}
		if hdop, err := strconv.ParseFloat(fields[8], 64); err == nil && hdop > 0 {
			rep.HasHDOP = true
			rep.HDOP = hdop
		}
		if alt, err := strconv.ParseFloat(fields[9], 64); err == nil {
			rep.HasElevation = true
			rep.ElevMeters = alt
		}
		if lat, ok1 := parseNMEACoord(fields[2], fields[3], false); ok1 {
			if lon, ok2 := parseNMEACoord(fields[4], fields[5], true); ok2 {
				rep.HasPosition = true
				rep.LatDeg = lat
				rep.LonDeg = lon
			}
		}
		if d.lastDateY >= 2020 {
			if t, ok := parseNMEATimeWithDate(fields[1], d.lastDateY, d.lastDateM, d.lastDateD); ok {
				rep.HasUTC = true
				rep.UTCTime = t
			}
		}
		return rep, true

	case "GSA":
		// $GPGSA,M,fixMode,sv1..sv12,pdop,hdop,vdop
		if len(fields) < 17 {
			return FixReport{}, false
		}
		rep := FixReport{
			Protocol:   ProtocolNMEA,
			Sentence:   "GSA",
			ReceivedAt: now,
		}
		if hdop, err := strconv.ParseFloat(fields[16], 64); err == nil && hdop > 0 {
			rep.HasHDOP = true
			rep.HDOP = hdop
		}
		return rep, rep.HasHDOP

	case "ZDA":
		// $GPZDA,hhmmss.ss,dd,mm,yyyy,ltzh,ltzm
		if len(fields) < 5 {
			return FixReport{}, false
		}
		day, e1 := strconv.Atoi(fields[2])
		mon, e2 := strconv.Atoi(fields[3])
		yr, e3 := strconv.Atoi(fields[4])
		if e1 != nil || e2 != nil || e3 != nil || yr < 2000 || mon < 1 || mon > 12 || day < 1 || day > 31 {
			return FixReport{}, false
		}
		if t, ok := parseNMEATimeWithDate(fields[1], yr, time.Month(mon), day); ok {
			d.lastDateY, d.lastDateM, d.lastDateD = yr, time.Month(mon), day
			return FixReport{
				Protocol:   ProtocolNMEA,
				Sentence:   "ZDA",
				ReceivedAt: now,
				HasUTC:     true,
				UTCTime:    t,
			}, true
		}
		return FixReport{}, false
	}
	return FixReport{}, false
}

func parseNMEATimeDate(hhmmss, ddmmyy string) (time.Time, bool) {
	if len(ddmmyy) != 6 {
		return time.Time{}, false
	}
	day, e1 := strconv.Atoi(ddmmyy[0:2])
	mon, e2 := strconv.Atoi(ddmmyy[2:4])
	yr2, e3 := strconv.Atoi(ddmmyy[4:6])
	if e1 != nil || e2 != nil || e3 != nil || mon < 1 || mon > 12 || day < 1 || day > 31 {
		return time.Time{}, false
	}
	yr := 2000 + yr2
	if yr2 >= 80 {
		yr = 1900 + yr2
	}
	return parseNMEATimeWithDate(hhmmss, yr, time.Month(mon), day)
}

func parseNMEATimeWithDate(hhmmss string, yr int, mon time.Month, day int) (time.Time, bool) {
	if len(hhmmss) < 6 {
		return time.Time{}, false
	}
	hr, e1 := strconv.Atoi(hhmmss[0:2])
	mi, e2 := strconv.Atoi(hhmmss[2:4])
	secF, e3 := strconv.ParseFloat(hhmmss[4:], 64)
	if e1 != nil || e2 != nil || e3 != nil || hr < 0 || hr > 23 || mi < 0 || mi > 59 || secF < 0 || secF >= 61 {
		return time.Time{}, false
	}
	sec := int(math.Floor(secF))
	nsec := int(math.Round((secF - float64(sec)) * 1e9))
	if nsec >= 1e9 {
		nsec = 0
		sec++
	}
	return time.Date(yr, mon, day, hr, mi, sec, nsec, time.UTC), true
}

func parseNMEACoord(raw, hemi string, isLon bool) (float64, bool) {
	if raw == "" || hemi == "" {
		return 0, false
	}
	degLen := 2
	if isLon {
		degLen = 3
	}
	if len(raw) < degLen+2 {
		return 0, false
	}
	deg, e1 := strconv.Atoi(raw[:degLen])
	mins, e2 := strconv.ParseFloat(raw[degLen:], 64)
	if e1 != nil || e2 != nil || mins < 0 || mins >= 60 {
		return 0, false
	}
	val := float64(deg) + mins/60.0
	switch strings.ToUpper(hemi) {
	case "S", "W":
		val = -val
	case "N", "E":
	default:
		return 0, false
	}
	return val, true
}

// --- u-blox UBX binary protocol ---

func (d *ProtocolDecoder) feedUBX(b byte, now time.Time, emit func(FixReport)) {
	switch d.ubxState {
	case 0:
		if b == 0xB5 {
			d.ubxState = 1
		}
	case 1:
		if b == 0x62 {
			d.ubxState = 2
			d.ubxCKA, d.ubxCKB = 0, 0
		} else if b != 0xB5 {
			d.ubxState = 0
		}
	case 2:
		d.ubxClass = b
		d.ubxAccum(b)
		d.ubxState = 3
	case 3:
		d.ubxID = b
		d.ubxAccum(b)
		d.ubxState = 4
	case 4:
		d.ubxLen = int(b)
		d.ubxAccum(b)
		d.ubxState = 5
	case 5:
		d.ubxLen |= int(b) << 8
		d.ubxAccum(b)
		if d.ubxLen > 512 {
			d.ubxState = 0
			return
		}
		d.ubxBuf = d.ubxBuf[:0]
		if d.ubxLen == 0 {
			d.ubxState = 7
		} else {
			d.ubxState = 6
		}
	case 6:
		d.ubxBuf = append(d.ubxBuf, b)
		d.ubxAccum(b)
		if len(d.ubxBuf) >= d.ubxLen {
			d.ubxState = 7
		}
	case 7:
		if b == d.ubxCKA {
			d.ubxState = 8
		} else {
			d.ubxState = 0
		}
	case 8:
		d.ubxState = 0
		if b == d.ubxCKB {
			if rep, ok := parseUBXPayload(d.ubxClass, d.ubxID, d.ubxBuf, now); ok {
				emit(rep)
			}
		}
	}
}

func (d *ProtocolDecoder) ubxAccum(b byte) {
	d.ubxCKA += b
	d.ubxCKB += d.ubxCKA
}

func parseUBXPayload(class, id byte, p []byte, now time.Time) (FixReport, bool) {
	// UBX-NAV-PVT (class 0x01, id 0x07, length 92)
	if class == 0x01 && id == 0x07 && len(p) >= 92 {
		yr := int(binary.LittleEndian.Uint16(p[4:6]))
		mon := time.Month(p[6])
		day := int(p[7])
		hr := int(p[8])
		mi := int(p[9])
		sec := int(p[10])
		validFlags := p[11]
		nano := int32(binary.LittleEndian.Uint32(p[16:20]))
		fixType := p[20]
		flags := p[21]
		numSV := int(p[23])
		lon := float64(int32(binary.LittleEndian.Uint32(p[24:28]))) * 1e-7
		lat := float64(int32(binary.LittleEndian.Uint32(p[28:32]))) * 1e-7
		hMSL := float64(int32(binary.LittleEndian.Uint32(p[36:40]))) * 1e-3
		pDOP := float64(binary.LittleEndian.Uint16(p[76:78])) * 0.01

		rep := FixReport{
			Protocol:     ProtocolUBX,
			Sentence:     "NAV-PVT",
			ReceivedAt:   now,
			HasFix:       true,
			FixValid:     (flags&0x01) != 0 && (fixType == 2 || fixType == 3 || fixType == 5), // 2D, 3D, or Time-Only
			HasSats:      true,
			Satellites:   numSV,
			HasPosition:  fixType >= 2,
			LatDeg:       lat,
			LonDeg:       lon,
			HasElevation: fixType >= 3,
			ElevMeters:   hMSL,
		}
		if rep.FixValid {
			rep.FixQuality = 1
			if (flags & 0x02) != 0 {
				rep.FixQuality = 2 // DGPS
			}
		}
		if pDOP > 0 && pDOP < 99 {
			rep.HasHDOP = true
			rep.HDOP = pDOP
		}
		// validDate (bit 0) & validTime (bit 1)
		if (validFlags&0x03) == 0x03 && yr >= 2000 && mon >= 1 && mon <= 12 && day >= 1 && day <= 31 {
			t := time.Date(yr, mon, day, hr, mi, sec, 0, time.UTC).Add(time.Duration(nano) * time.Nanosecond)
			rep.HasUTC = true
			rep.UTCTime = t
		}
		return rep, true
	}

	// UBX-TIM-TP (class 0x0D, id 0x01, length 16)
	if class == 0x0D && id == 0x01 && len(p) >= 16 {
		towMS := binary.LittleEndian.Uint32(p[0:4])
		week := binary.LittleEndian.Uint16(p[12:14])
		flags := p[14]
		if week > 1000 {
			t := gpsEpoch.Add(time.Duration(week)*7*24*time.Hour + time.Duration(towMS)*time.Millisecond)
			// If timeBase bit 0 == 0, it's GPS time; subtract 18s nominal leap offset if UTC flag not set.
			if (flags & 0x01) == 0 {
				t = t.Add(-18 * time.Second)
			}
			return FixReport{
				Protocol:   ProtocolUBX,
				Sentence:   "TIM-TP",
				ReceivedAt: now,
				HasUTC:     true,
				UTCTime:    t,
			}, true
		}
	}
	return FixReport{}, false
}

// --- Trimble TSIP binary protocol (Thunderbolt / Resolution-T / Acutime) ---

func (d *ProtocolDecoder) feedTSIP(b byte, now time.Time, emit func(FixReport)) {
	const (
		dle = 0x10
		etx = 0x03
	)
	if !d.inTSIP {
		if b == dle {
			d.inTSIP = true
			d.tsipDLE = false
			d.tsipBuf = d.tsipBuf[:0]
		}
		return
	}
	if d.tsipDLE {
		d.tsipDLE = false
		if b == etx {
			d.inTSIP = false
			if len(d.tsipBuf) >= 2 {
				if rep, ok := d.parseTSIP(d.tsipBuf, now); ok {
					emit(rep)
				}
			}
			d.tsipBuf = d.tsipBuf[:0]
			return
		}
		if b == dle {
			// Stuffed DLE -> literal 0x10
			if len(d.tsipBuf) < 256 {
				d.tsipBuf = append(d.tsipBuf, dle)
			}
			return
		}
		// Unescaped DLE followed by new packet ID -> resync cleanly
		d.tsipBuf = d.tsipBuf[:0]
		d.tsipBuf = append(d.tsipBuf, b)
		return
	}
	if b == dle {
		d.tsipDLE = true
		return
	}
	if len(d.tsipBuf) >= 256 {
		d.inTSIP = false
		d.tsipBuf = d.tsipBuf[:0]
		return
	}
	d.tsipBuf = append(d.tsipBuf, b)
}

func (d *ProtocolDecoder) parseTSIP(pkt []byte, now time.Time) (FixReport, bool) {
	if len(pkt) < 2 {
		return FixReport{}, false
	}
	id := pkt[0]
	body := pkt[1:]

	// 0x8F super-packets (Thunderbolt / Resolution-T primary & supplemental timing)
	if id == 0x8F && len(body) >= 1 {
		sub := body[0]
		switch sub {
		case 0xAB:
			// 0x8F-AB Primary Timing Packet (17 bytes incl. subcode)
			// [0]=0xAB, [1..4]=TOW(uint32), [5..6]=Week(uint16), [7..8]=UTCOffset(int16),
			// [9]=TimingFlags, [10]=Sec, [11]=Min, [12]=Hour, [13]=Day, [14]=Month, [15..16]=Year(uint16)
			if len(body) < 17 {
				return FixReport{}, false
			}
			utcOff := int(int16(binary.BigEndian.Uint16(body[7:9])))
			if utcOff >= 10 && utcOff <= 40 {
				d.tsipUTCOffsetSec = utcOff
			}
			flags := body[9]
			sec := int(body[10])
			mi := int(body[11])
			hr := int(body[12])
			day := int(body[13])
			mon := time.Month(body[14])
			yr := int(binary.BigEndian.Uint16(body[15:17]))

			timeNotSet := (flags & 0x04) != 0
			noUTCInfo := (flags & 0x08) != 0
			rep := FixReport{
				Protocol:   ProtocolTSIP,
				Sentence:   "TSIP-8FAB",
				ReceivedAt: now,
			}
			if !timeNotSet && yr >= 2000 && mon >= 1 && mon <= 12 && day >= 1 && day <= 31 && hr < 24 && mi < 60 && sec < 61 {
				t := time.Date(yr, mon, day, hr, mi, sec, 0, time.UTC)
				// Bit 0 == 0 means GPS time (not UTC); subtract UTC offset when known.
				if (flags&0x01) == 0 && !noUTCInfo {
					t = t.Add(-time.Duration(d.tsipUTCOffsetSec) * time.Second)
				}
				rep.HasUTC = true
				rep.UTCTime = t
			}
			return rep, rep.HasUTC

		case 0xAC:
			// 0x8F-AC Supplemental Timing Packet (68 bytes incl. subcode)
			// [1]=ReceiverMode (0=Auto, 1=SingleSat, 3=Horiz2D, 4=Full3D, 7=OverdeterminedClock)
			// [2]=DiscipliningMode (0=NormalLocked, 1=PowerUp, 2=AutoHoldover, 3=ManualHoldover, 4=Recovery, 6=Disabled)
			// [10..11]=CriticalAlarms, [12..13]=MinorAlarms, [14]=GPSDecodingStatus (0=DoingFixes)
			// [36..43]=Lat(float64 rad), [44..51]=Lon(float64 rad), [52..59]=Alt(float64 m)
			if len(body) < 16 {
				return FixReport{}, false
			}
			rxMode := body[1]
			discMode := body[2]
			critAlarms := binary.BigEndian.Uint16(body[10:12])
			decodeStatus := body[14]

			fixOK := decodeStatus == 0 && critAlarms == 0 && (rxMode == 3 || rxMode == 4 || rxMode == 7 || rxMode == 0)
			inHoldover := discMode == 2 || discMode == 3 || discMode == 4

			rep := FixReport{
				Protocol:     ProtocolTSIP,
				Sentence:     "TSIP-8FAC",
				ReceivedAt:   now,
				HasFix:       true,
				FixValid:     fixOK,
				HasHoldover:  true,
				InHoldover:   inHoldover,
				ReceiverMode: tsipReceiverModeName(rxMode),
			}
			if fixOK {
				rep.FixQuality = 1
			}
			if len(body) >= 60 {
				latRad := math.Float64frombits(binary.BigEndian.Uint64(body[36:44]))
				lonRad := math.Float64frombits(binary.BigEndian.Uint64(body[44:52]))
				altM := math.Float64frombits(binary.BigEndian.Uint64(body[52:60]))
				latDeg := latRad * 180.0 / math.Pi
				lonDeg := lonRad * 180.0 / math.Pi
				if !math.IsNaN(latDeg) && !math.IsNaN(lonDeg) && math.Abs(latDeg) <= 90 && math.Abs(lonDeg) <= 180 && (latDeg != 0 || lonDeg != 0) {
					rep.HasPosition = true
					rep.LatDeg = latDeg
					rep.LonDeg = lonDeg
					if !math.IsNaN(altM) && !math.IsInf(altM, 0) {
						rep.HasElevation = true
						rep.ElevMeters = altM
					}
				}
			}
			return rep, true
		}
	}

	// 0x84 Double-Precision LLA Position (36 bytes)
	if id == 0x84 && len(body) >= 24 {
		latDeg := math.Float64frombits(binary.BigEndian.Uint64(body[0:8])) * 180.0 / math.Pi
		lonDeg := math.Float64frombits(binary.BigEndian.Uint64(body[8:16])) * 180.0 / math.Pi
		altM := math.Float64frombits(binary.BigEndian.Uint64(body[16:24]))
		if !math.IsNaN(latDeg) && !math.IsNaN(lonDeg) && math.Abs(latDeg) <= 90 && math.Abs(lonDeg) <= 180 {
			return FixReport{
				Protocol:     ProtocolTSIP,
				Sentence:     "TSIP-84",
				ReceivedAt:   now,
				HasPosition:  true,
				LatDeg:       latDeg,
				LonDeg:       lonDeg,
				HasElevation: !math.IsNaN(altM),
				ElevMeters:   altM,
			}, true
		}
	}
	return FixReport{}, false
}

func tsipReceiverModeName(m byte) string {
	switch m {
	case 0:
		return "Automatic"
	case 1:
		return "Single-Satellite"
	case 3:
		return "2D Fix"
	case 4:
		return "3D Fix"
	case 7:
		return "Overdetermined Clock"
	default:
		return fmt.Sprintf("Mode %d", m)
	}
}
