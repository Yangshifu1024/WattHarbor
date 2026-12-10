package charging

import (
	"slices"
	"time"

	"wattharbor/internal/domain/pricing"
)

type spanWindow struct {
	deviceID       string
	port           uint8
	startedAt      time.Time
	endedAt        time.Time
	energyWh       uint32
	chargedSeconds uint32
}

type timedReading struct {
	receivedAt time.Time
	reading    Reading
}

func (t timedReading) less(other timedReading) bool {
	if t.reading.ChargedSeconds != other.reading.ChargedSeconds {
		return t.reading.ChargedSeconds < other.reading.ChargedSeconds
	}
	return t.receivedAt.Before(other.receivedAt)
}

func (t timedReading) sameTimeKey(other timedReading) bool {
	return t.reading.ChargedSeconds == other.reading.ChargedSeconds && t.receivedAt.Equal(other.receivedAt)
}

// Measurements 从连续心跳采样中校验时间/电量单调性并还原严格计费分段。
type Measurements struct {
	span             spanWindow
	start            time.Time
	readings         []timedReading
	endEnergySuspect bool
}

// NewMeasurementsForEnd 基于结束事件帧构造分段收集器。
func NewMeasurementsForEnd(start time.Time, end *Event) (*Measurements, bool) {
	if end == nil {
		return nil, false
	}
	return newMeasurements(start, spanWindow{
		deviceID:       end.DeviceID,
		port:           end.Port,
		startedAt:      end.StartedAt.UTC(),
		endedAt:        end.EndedAt.UTC(),
		energyWh:       end.EnergyWh,
		chargedSeconds: end.ChargedSeconds,
	})
}

func newMeasurements(start time.Time, end spanWindow) (*Measurements, bool) {
	zero := pricing.GoZeroTime()
	s := start.UTC()
	es := end.startedAt.UTC()
	ee := end.endedAt.UTC()
	if s.IsZero() || s.Equal(zero) || es.IsZero() || es.Equal(zero) {
		return nil, false
	}
	elapsed := ee.Sub(s)
	if elapsed < 0 || elapsed > 7*24*time.Hour {
		return nil, false
	}
	if ee.Sub(es) != time.Duration(end.chargedSeconds)*time.Second {
		return nil, false
	}
	if absDuration(s.Sub(es)) > clockSkew {
		return nil, false
	}
	return &Measurements{
		span:  end,
		start: s,
	}, true
}

// Push 校验并纳入单条设备事件中的目标端口心跳读数；任一异常导致证据不可信时返回 false。
func (m *Measurements) Push(sample *Event) bool {
	if sample == nil {
		return false
	}
	if sample.Type != "heartbeat" || sample.DeviceID != m.span.deviceID {
		return true
	}
	recv := sample.ReceivedAt.UTC()
	for _, r := range sample.ChargingPorts {
		if r.Port != m.span.port {
			continue
		}
		at := m.span.startedAt.Add(time.Duration(r.ChargedSeconds) * time.Second)
		if absDuration(recv.Sub(at)) > clockSkew ||
			r.ChargedSeconds > m.span.chargedSeconds ||
			r.ChargedMWh%1000 != 0 {
			return false
		}
		if r.ChargedMWh/1000 > m.span.energyWh {
			m.endEnergySuspect = true
			return false
		}
		if len(m.readings) >= MaxSessionSamples {
			return false
		}
		m.readings = append(m.readings, timedReading{
			receivedAt: recv,
			reading:    r,
		})
	}
	return true
}

// Finish 排序归并心跳读数并生成覆盖至 endedAt 的实测能量分段。
func (m *Measurements) Finish() ([]pricing.MeterSegment, bool) {
	slices.SortStableFunc(m.readings, func(a, b timedReading) int {
		if a.sameTimeKey(b) {
			return 0
		}
		if a.less(b) {
			return -1
		}
		return 1
	})

	end := m.span
	cursor := m.start
	var prevWh uint32
	var prevPower *uint32
	segments := make([]pricing.MeterSegment, 0, len(m.readings))

	for i := 0; i < len(m.readings); {
		j := i + 1
		for j < len(m.readings) && m.readings[i].sameTimeKey(m.readings[j]) {
			if m.readings[j].reading != m.readings[i].reading {
				return nil, false
			}
			j++
		}
		reading := m.readings[i].reading
		at := end.startedAt.Add(time.Duration(reading.ChargedSeconds) * time.Second)
		wh := reading.ChargedMWh / 1000
		pwr := reading.watts()
		if !at.After(cursor) {
			if wh != prevWh || cursor.Sub(at) > clockSkew {
				return nil, false
			}
		} else {
			if wh < prevWh {
				return nil, false
			}
			segments = append(segments, makeSegment(cursor, at, wh-prevWh, prevPower, pwr))
			cursor = at
			prevWh = wh
		}
		pCopy := pwr
		prevPower = &pCopy
		i = j
	}
	if len(segments) == 0 {
		return nil, false
	}
	if cursor.Equal(end.endedAt) {
		if prevWh != end.energyWh {
			return nil, false
		}
	} else {
		fallbackP := uint32(0)
		if prevPower != nil {
			fallbackP = *prevPower
		}
		segments = append(segments, makeSegment(cursor, end.endedAt, end.energyWh-prevWh, prevPower, fallbackP))
	}
	return segments, true
}

func measurementsUntil(start time.Time, span spanWindow, samples []Event) (*Measurements, bool) {
	if len(samples) > MaxSessionSamples {
		return nil, false
	}
	m, ok := newMeasurements(start, span)
	if !ok {
		return nil, false
	}
	for i := range samples {
		if !samples[i].ReceivedAt.UTC().After(span.endedAt) {
			if !m.Push(&samples[i]) {
				return nil, false
			}
		}
	}
	return m, true
}

// Observation 描述一次在线观测的毫瓦时及估费 Meter。
type Observation struct {
	ChargedMWh uint32
	Meter      pricing.Meter
}

// BudgetMeter 为自动预算停机判定筛选新鲜的整 Wh 心跳并生成严格实测分段。
func BudgetMeter(start, now time.Time, device string, port uint8, samples []Event, maxAge time.Duration) (pricing.Meter, bool) {
	sUTC := start.UTC()
	nUTC := now.UTC()
	var bestAt time.Time
	var bestR Reading
	found := false

	for i := range samples {
		at, ok := samples[i].HeartbeatAt()
		if !ok || samples[i].DeviceID != device || at.Before(sUTC) || at.After(nUTC) || nUTC.Sub(at) > maxAge {
			continue
		}
		for _, r := range samples[i].ChargingPorts {
			if r.Port == port && r.ChargedMWh%1000 == 0 {
				if !found || at.After(bestAt) {
					bestAt = at
					bestR = r
					found = true
				}
				break
			}
		}
	}
	if !found {
		return pricing.Meter{}, false
	}
	span := spanWindow{
		deviceID:       device,
		port:           port,
		startedAt:      bestAt.Add(-time.Duration(bestR.ChargedSeconds) * time.Second),
		endedAt:        bestAt,
		energyWh:       bestR.ChargedMWh / 1000,
		chargedSeconds: bestR.ChargedSeconds,
	}
	var segs []pricing.MeterSegment
	if m, ok := measurementsUntil(sUTC, span, samples); ok {
		if finished, ok := m.Finish(); ok {
			segs = finished
		}
	}
	return pricing.Meter{
		ReviewRequired: false,
		StartedAt:      sUTC,
		EndedAt:        bestAt,
		ChargedWh:      span.energyWh,
		ChargedSeconds: span.chargedSeconds,
		Segments:       segs,
	}, true
}

// Observe 提取目标端口在 [start, now] 内的最新心跳读数，并在样本可构成完整过程时补全实时短间隔功率估算。
func Observe(start, now time.Time, device string, port uint8, samples []Event) (*Observation, bool) {
	sUTC := start.UTC()
	nUTC := now.UTC()
	var bestSample *Event
	var bestR Reading
	for i := range samples {
		sp := &samples[i]
		recv := sp.ReceivedAt.UTC()
		if sp.Type != "heartbeat" || sp.DeviceID != device || recv.Before(sUTC) || recv.After(nUTC) {
			continue
		}
		for _, r := range sp.ChargingPorts {
			if r.Port == port {
				if bestSample == nil || recv.After(bestSample.ReceivedAt.UTC()) {
					bestSample = sp
					bestR = r
				}
				break
			}
		}
	}
	if bestSample == nil {
		return nil, false
	}
	bestAt := bestSample.ReceivedAt.UTC()
	span := spanWindow{
		deviceID:       device,
		port:           port,
		startedAt:      bestAt.Add(-time.Duration(bestR.ChargedSeconds) * time.Second),
		endedAt:        bestAt,
		energyWh:       bestR.ChargedMWh / 1000,
		chargedSeconds: bestR.ChargedSeconds,
	}
	var segs []pricing.MeterSegment
	if m, ok := measurementsUntil(sUTC, span, samples); ok {
		if finished, ok := m.Finish(); ok {
			supplementLivePower(sUTC, span, m.readings, finished)
			segs = finished
		}
	}
	return &Observation{
		ChargedMWh: bestR.ChargedMWh,
		Meter: pricing.Meter{
			ReviewRequired: bestR.ChargedMWh%1000 != 0,
			StartedAt:      sUTC,
			EndedAt:        span.endedAt,
			ChargedWh:      span.energyWh,
			ChargedSeconds: span.chargedSeconds,
			Segments:       segs,
		},
	}, true
}

func supplementLivePower(start time.Time, span spanWindow, readings []timedReading, segments []pricing.MeterSegment) {
	if len(segments) == 0 {
		return
	}
	first := &segments[0]
	if first.PowerW == nil && first.EndedAt.Sub(start) <= 30*time.Second && len(readings) > 0 {
		p := readings[0].reading.watts()
		first.PowerW = &p
		first.PeakW = p
	}
	prev := first.PowerW
	for i := 1; i < len(segments); i++ {
		seg := &segments[i]
		if seg.PowerW == nil && seg.EndedAt.Sub(seg.StartedAt) <= 180*time.Second && prev != nil {
			startSecs := int64(seg.StartedAt.Sub(span.startedAt).Seconds())
			endSecs := int64(seg.EndedAt.Sub(span.startedAt).Seconds())
			left := partitionReadings(readings, startSecs)
			right := partitionReadings(readings, endSecs)
			p := *prev
			if left > 0 {
				p = readings[left-1].reading.watts()
			}
			pCopy := p
			seg.PowerW = &pCopy
			peak := p
			for k := left; k < right; k++ {
				if w := readings[k].reading.watts(); w > peak {
					peak = w
				}
			}
			seg.PeakW = peak
		}
		prev = seg.PowerW
	}
}

func partitionReadings(readings []timedReading, limitSecs int64) int {
	lo, hi := 0, len(readings)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if int64(readings[mid].reading.ChargedSeconds) <= limitSecs {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

func makeSegment(start, end time.Time, energyWh uint32, prevPower *uint32, power uint32) pricing.MeterSegment {
	var pw *uint32
	var peak uint32
	if prevPower != nil && end.Sub(start) <= powerWindow {
		p := *prevPower
		pw = &p
		if power > p {
			peak = power
		} else {
			peak = p
		}
	}
	return pricing.MeterSegment{
		StartedAt: start,
		EndedAt:   end,
		EnergyWh:  energyWh,
		PeakW:     peak,
		PowerW:    pw,
	}
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
