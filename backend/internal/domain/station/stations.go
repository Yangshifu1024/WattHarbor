// Package station 提供 C 端公开站点附近查询、详情展示及结合 Gateway 运行态的端口统计。
package station

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"wattharbor/internal/domain/announcement"
	"wattharbor/internal/domain/device"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/serviceclient"
)

const stationFields = `id, name, address, CAST(longitude AS CHAR) AS longitude,
	CAST(latitude AS CHAR) AS latitude, CAST(status AS CHAR) AS status, contact_phone`

// ErrInvalidCoordinates 表示经纬度或半径参数格式/范围无效，并携带中文提示。
type ErrInvalidCoordinates struct {
	Message string
}

func (e ErrInvalidCoordinates) Error() string { return e.Message }

// ErrStationIDInvalid 表示站点路径 ID 非正整数。
var ErrStationIDInvalid = errors.New("站点 ID 无效")

// Station 描述公开站点基础档案信息，ID 同时返回数值与十进制文本。
type Station struct {
	ID           uint64  `json:"id"`
	IDText       string  `json:"id_text"`
	Name         string  `json:"name"`
	Address      *string `json:"address"`
	Longitude    string  `json:"longitude"`
	Latitude     string  `json:"latitude"`
	Status       string  `json:"status"`
	ContactPhone *string `json:"contact_phone"`
}

// Counts 描述站点或设备的物理端口数量统计；未知运行态时保持为 nil。
type Counts struct {
	AvailablePortCount *uint64 `json:"available_port_count"`
	TotalPortCount     *uint64 `json:"total_port_count"`
}

func zeroCounts() Counts {
	z1 := uint64(0)
	z2 := uint64(0)
	return Counts{AvailablePortCount: &z1, TotalPortCount: &z2}
}

func (c *Counts) add(next Counts) {
	if c.AvailablePortCount != nil && next.AvailablePortCount != nil {
		v := *c.AvailablePortCount + *next.AvailablePortCount
		c.AvailablePortCount = &v
	} else {
		c.AvailablePortCount = nil
	}
	if c.TotalPortCount != nil && next.TotalPortCount != nil {
		v := *c.TotalPortCount + *next.TotalPortCount
		c.TotalPortCount = &v
	} else {
		c.TotalPortCount = nil
	}
}

// Nearby 描述附近站点分页条目（含端口统计及可选距离 km）。
type Nearby struct {
	Station
	Counts
	DistanceKM *float64 `json:"distance_km"`
}

// Runtime 描述站点详情页下挂单台设备的运营状态与实时运行状态。
type Runtime struct {
	Counts
	DeviceID         string     `json:"device_id"`
	Status           string     `json:"status"`
	LastHeartbeatAt  *time.Time `json:"last_heartbeat_at"`
	Online           bool       `json:"online"`
	RuntimeAvailable bool       `json:"runtime_available"`
}

// Detail 描述公开站点详情响应（站点档案 + 生效公告 + 关联设备运行视图）。
type Detail struct {
	Station
	Announcements []announcement.Public `json:"announcements"`
	Devices       []Runtime             `json:"devices"`
}

// NearbyListReply 描述附近站点分页响应体。
type NearbyListReply struct {
	Items    []Nearby `json:"items"`
	Page     uint32   `json:"page"`
	PageSize uint32   `json:"page_size"`
	Located  bool     `json:"located"`
}

type stationDeviceEntity struct {
	stationID uint64
	deviceID  string
	status    string
}

// ParseCoordinates 解析经纬度参数；两者均缺省时返回 (nil, nil)。
func ParseCoordinates(rawQuery string) (*[2]float64, error) {
	lonStr, hasLon := paging.QueryFirst(rawQuery, "longitude")
	latStr, hasLat := paging.QueryFirst(rawQuery, "latitude")
	if (!hasLon || lonStr == "") && (!hasLat || latStr == "") {
		return nil, nil
	}
	if lonStr == "" || latStr == "" {
		return nil, ErrInvalidCoordinates{Message: "经纬度需同时提供"}
	}
	lon, err1 := strconv.ParseFloat(lonStr, 64)
	lat, err2 := strconv.ParseFloat(latStr, 64)
	if err1 != nil || err2 != nil {
		return nil, ErrInvalidCoordinates{Message: "经纬度格式无效"}
	}
	if lon < -180 || lon > 180 || lat < -90 || lat > 90 {
		return nil, ErrInvalidCoordinates{Message: "经纬度超出有效范围"}
	}
	pair := [2]float64{lon, lat}
	return &pair, nil
}

// ParseRadiusKM 解析附近站点的公里半径（1..=50），缺省返回 50.0。
func ParseRadiusKM(rawQuery string) (float64, error) {
	rStr, ok := paging.QueryFirst(rawQuery, "radius_km")
	if !ok || rStr == "" {
		return 50.0, nil
	}
	val, err := strconv.ParseFloat(rStr, 64)
	if err != nil || val < 1.0 || val > 50.0 {
		return 0, ErrInvalidCoordinates{Message: "搜索半径须为1至50公里"}
	}
	return val, nil
}

// ListNearby 分页查询启用的充电站点，提供经纬度时按地球半径过滤并按距离升序返回。
func ListNearby(ctx context.Context, db *sql.DB, gw *serviceclient.Client, rawQuery string) (*NearbyListReply, error) {
	coords, err := ParseCoordinates(rawQuery)
	if err != nil {
		return nil, err
	}
	fallback := uint32(10)
	if coords != nil {
		fallback = 20
	}
	page, err := paging.Read(rawQuery, fallback)
	if err != nil {
		return nil, ErrInvalidCoordinates{Message: err.Error()}
	}
	radius, err := ParseRadiusKM(rawQuery)
	if err != nil {
		return nil, err
	}

	var args []any
	var sqlStr string
	if coords != nil {
		lon, lat := coords[0], coords[1]
		sqlStr = `SELECT * FROM (SELECT ` + stationFields + `,
			ROUND(6371 * ACOS(LEAST(1, COS(RADIANS(?)) * COS(RADIANS(latitude)) * COS(RADIANS(longitude) - RADIANS(?)) + SIN(RADIANS(?)) * SIN(RADIANS(latitude)))), 3) AS distance_km
			FROM station WHERE deleted_at IS NULL AND status = 'active') nearby
			WHERE distance_km <= ? ORDER BY distance_km ASC, id ASC LIMIT ? OFFSET ?`
		args = append(args, lat, lon, lat, radius, page.Size, page.Offset())
	} else {
		sqlStr = `SELECT ` + stationFields + `, NULL AS distance_km FROM station
			WHERE deleted_at IS NULL AND status = 'active' ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`
		args = append(args, page.Size, page.Offset())
	}

	rows, err := db.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]Nearby, 0)
	stationIndex := make(map[uint64]int)
	var stationIDs []uint64
	for rows.Next() {
		var item Nearby
		var addr, phone sql.NullString
		var dist sql.NullFloat64
		if err := rows.Scan(
			&item.ID, &item.Name, &addr, &item.Longitude, &item.Latitude, &item.Status, &phone, &dist,
		); err != nil {
			return nil, err
		}
		item.IDText = strconv.FormatUint(item.ID, 10)
		if addr.Valid {
			v := addr.String
			item.Address = &v
		}
		if phone.Valid {
			v := phone.String
			item.ContactPhone = &v
		}
		if dist.Valid {
			v := dist.Float64
			item.DistanceKM = &v
		}
		item.Counts = zeroCounts()
		stationIndex[item.ID] = len(items)
		stationIDs = append(stationIDs, item.ID)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	devRows, err := loadStationDevices(ctx, db, stationIDs)
	if err != nil {
		return nil, err
	}
	views := buildRuntimeViews(ctx, gw, devRows)
	for i, dr := range devRows {
		if idx, ok := stationIndex[dr.stationID]; ok {
			items[idx].Counts.add(views[i].Counts)
		}
	}

	return &NearbyListReply{
		Items:    items,
		Page:     page.Number,
		PageSize: page.Size,
		Located:  coords != nil,
	}, nil
}

// GetDetail 读取指定启用站点的详情、有效公告及关联设备实时端口情况；未找到返回 sql.ErrNoRows。
func GetDetail(ctx context.Context, db *sql.DB, gw *serviceclient.Client, stationID uint64) (*Detail, error) {
	if stationID == 0 {
		return nil, ErrStationIDInvalid
	}
	var st Station
	var addr, phone sql.NullString
	err := db.QueryRowContext(
		ctx,
		`SELECT `+stationFields+` FROM station WHERE deleted_at IS NULL AND status = 'active' AND id = ?`,
		stationID,
	).Scan(&st.ID, &st.Name, &addr, &st.Longitude, &st.Latitude, &st.Status, &phone)
	if err != nil {
		return nil, err
	}
	st.IDText = strconv.FormatUint(st.ID, 10)
	if addr.Valid {
		v := addr.String
		st.Address = &v
	}
	if phone.Valid {
		v := phone.String
		st.ContactPhone = &v
	}

	ann, err := announcement.ListActive(ctx, db, 50, 0, &stationID)
	if err != nil {
		return nil, fmt.Errorf("站点公告暂时无法读取: %w", err)
	}
	devRows, err := loadStationDevices(ctx, db, []uint64{stationID})
	if err != nil {
		return nil, fmt.Errorf("站点设备暂时无法读取: %w", err)
	}
	views := buildRuntimeViews(ctx, gw, devRows)
	return &Detail{
		Station:       st,
		Announcements: ann,
		Devices:       views,
	}, nil
}

func loadStationDevices(ctx context.Context, db *sql.DB, ids []uint64) ([]stationDeviceEntity, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	placeholders := strings.Repeat("?,", len(ids))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := db.QueryContext(
		ctx,
		fmt.Sprintf(
			`SELECT station_id, device_id, CAST(status AS CHAR) FROM device_meta
			 WHERE deleted_at IS NULL AND status <> 'retired' AND station_id IN (%s)
			 ORDER BY station_id, device_id`,
			placeholders,
		),
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]stationDeviceEntity, 0)
	for rows.Next() {
		var r stationDeviceEntity
		if err := rows.Scan(&r.stationID, &r.deviceID, &r.status); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func buildRuntimeViews(ctx context.Context, gw *serviceclient.Client, devs []stationDeviceEntity) []Runtime {
	ids := make([]string, len(devs))
	for i, d := range devs {
		ids[i] = d.deviceID
	}
	known := device.ReadSummaries(ctx, gw, ids)
	now := time.Now().UTC()
	out := make([]Runtime, 0, len(devs))
	for _, d := range devs {
		sum, ok := known[d.deviceID]
		var totalPtr, availPtr *uint64
		var lastHB *time.Time
		online := false
		if ok {
			if sum.Ports != nil {
				tot := uint64(len(sum.Ports))
				totalPtr = &tot
				if d.status == "enabled" {
					if sum.AvailablePortCount != nil {
						av := uint64(*sum.AvailablePortCount)
						availPtr = &av
					}
				} else {
					z := uint64(0)
					availPtr = &z
				}
			}
			if sum.LastHeartbeatAt != nil {
				t := sum.LastHeartbeatAt.UTC()
				lastHB = &t
				online = now.Sub(t) < time.Hour
			}
		}
		out = append(out, Runtime{
			Counts: Counts{
				AvailablePortCount: availPtr,
				TotalPortCount:     totalPtr,
			},
			DeviceID:         d.deviceID,
			Status:           d.status,
			LastHeartbeatAt:  lastHB,
			Online:           online,
			RuntimeAvailable: ok,
		})
	}
	return out
}
