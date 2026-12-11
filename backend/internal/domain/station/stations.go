// Package station 提供 C 端公开站点附近查询、详情展示及结合 Gateway 运行态的端口统计。
package station

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/domain/announcement"
	"wattharbor/internal/domain/device"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
)

// StationEntity 是 `station` 表的 ORM 映射模型。
type StationEntity struct {
	ID                uint64     `db:"id"`
	Name              string     `db:"name"`
	Address           *string    `db:"address"`
	Longitude         float64    `db:"longitude"`
	Latitude          float64    `db:"latitude"`
	ContactPhone      *string    `db:"contact_phone"`
	Status            string     `db:"status"`
	InsuranceEnabled  bool       `db:"insurance_enabled"`
	PricingTemplateID *uint64    `db:"pricing_template_id"`
	ConfigJSON        *string    `db:"config_json"`
	CreatedAt         time.Time  `db:"created_at"`
	UpdatedAt         time.Time  `db:"updated_at"`
	DeletedAt         *time.Time `db:"deleted_at"`
	DeletedBy         *uint64    `db:"deleted_by"`
}

// TableName 返回站点表名。
func (StationEntity) TableName() string { return "station" }

type stationScanEntity struct {
	ID               uint64   `db:"id"`
	Name             string   `db:"name"`
	Address          *string  `db:"address"`
	Longitude        string   `db:"longitude"`
	Latitude         string   `db:"latitude"`
	Status           string   `db:"status"`
	InsuranceEnabled bool     `db:"insurance_enabled"`
	ContactPhone     *string  `db:"contact_phone"`
	DistanceKM       *float64 `db:"distance_km"`
}

func selectStationCols(q *db.Query) *db.Query {
	return q.Select("id", "name", "address").
		SelectRaw("CAST(longitude AS CHAR) AS longitude, CAST(latitude AS CHAR) AS latitude, CAST(status AS CHAR) AS status").
		Select("insurance_enabled", "contact_phone")
}

func (r stationScanEntity) toStation() Station {
	return Station{
		ID:               r.ID,
		IDText:           strconv.FormatUint(r.ID, 10),
		Name:             r.Name,
		Address:          r.Address,
		Longitude:        r.Longitude,
		Latitude:         r.Latitude,
		Status:           r.Status,
		InsuranceEnabled: r.InsuranceEnabled,
		ContactPhone:     r.ContactPhone,
	}
}

// ErrInvalidCoordinates 表示经纬度或半径参数格式/范围无效，并携带中文提示。
type ErrInvalidCoordinates struct {
	Message string
}

func (e ErrInvalidCoordinates) Error() string { return e.Message }

// ErrStationIDInvalid 表示站点路径 ID 非正整数。
var ErrStationIDInvalid = errors.New("站点 ID 无效")

// Station 描述公开站点基础档案信息，ID 同时返回数值与十进制文本。
type Station struct {
	ID               uint64  `json:"id"`
	IDText           string  `json:"id_text"`
	Name             string  `json:"name"`
	Address          *string `json:"address"`
	Longitude        string  `json:"longitude"`
	Latitude         string  `json:"latitude"`
	Status           string  `json:"status"`
	InsuranceEnabled bool    `json:"insurance_enabled"`
	ContactPhone     *string `json:"contact_phone"`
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
	HasMore  bool     `json:"has_more"`
	Located  bool     `json:"located"`
}

type stationDeviceEntity struct {
	StationID uint64 `db:"station_id"`
	DeviceID  string `db:"device_id"`
	Status    string `db:"status"`
}

// TableName 返回设备元数据表名。
func (stationDeviceEntity) TableName() string { return "device_meta" }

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
	if math.IsNaN(lon) || math.IsNaN(lat) || lon < -180 || lon > 180 || lat < -90 || lat > 90 {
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
	if err != nil || math.IsNaN(val) || val < 1.0 || val > 50.0 {
		return 0, ErrInvalidCoordinates{Message: "搜索半径须为1至50公里"}
	}
	return val, nil
}

// ListNearby 分页查询启用的充电站点，提供经纬度时按地球半径过滤并按距离升序返回。
func ListNearby(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, rawQuery string) (*NearbyListReply, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, err
		}
	}
	return ListNearbyCtx(ctx, gw, rawQuery)
}

// ListNearbyCtx 基于 ctx 携带的数据库连接分页查询启用的充电站点。
func ListNearbyCtx(ctx context.Context, gw *serviceclient.Client, rawQuery string) (*NearbyListReply, error) {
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

	var scanned []stationScanEntity
	if coords != nil {
		lon, lat := coords[0], coords[1]
		inner := selectStationCols(db.Table("station")).
			SelectRaw(
				"ROUND(6371 * ACOS(LEAST(1, COS(RADIANS(?)) * COS(RADIANS(latitude)) * COS(RADIANS(longitude) - RADIANS(?)) + SIN(RADIANS(?)) * SIN(RADIANS(latitude)))), 3) AS distance_km",
				lat, lon, lat,
			).
			WhereNull("deleted_at").
			WhereEq("status", "active")
		inner = withinSearchBounds(inner, lon, lat, radius)
		scanned, err = db.TableSub(inner, "nearby").
			WhereLe("distance_km", radius).
			OrderBy("distance_km").
			OrderBy("id").
			Limit(int(page.Size) + 1).
			Offset(int(page.Offset())).
			Get[stationScanEntity](ctx)
	} else {
		scanned, err = selectStationCols(db.Table("station")).
			SelectRaw("NULL AS distance_km").
			WhereNull("deleted_at").
			WhereEq("status", "active").
			OrderByDesc("created_at").
			OrderByDesc("id").
			Limit(int(page.Size) + 1).
			Offset(int(page.Offset())).
			Get[stationScanEntity](ctx)
	}
	if err != nil {
		return nil, err
	}

	hasMore := len(scanned) > int(page.Size)
	if hasMore {
		scanned = scanned[:page.Size]
	}
	items := make([]Nearby, 0, len(scanned))
	stationIndex := make(map[uint64]int, len(scanned))
	stationIDs := make([]uint64, 0, len(scanned))
	for _, r := range scanned {
		item := Nearby{
			Station:    r.toStation(),
			Counts:     zeroCounts(),
			DistanceKM: r.DistanceKM,
		}
		stationIndex[item.ID] = len(items)
		stationIDs = append(stationIDs, item.ID)
		items = append(items, item)
	}

	devRows, err := loadStationDevices(ctx, stationIDs)
	if err != nil {
		return nil, err
	}
	views := buildRuntimeViews(ctx, gw, devRows)
	for i, dr := range devRows {
		if idx, ok := stationIndex[dr.StationID]; ok {
			items[idx].Counts.add(views[i].Counts)
		}
	}

	return &NearbyListReply{
		Items:    items,
		Page:     page.Number,
		PageSize: page.Size,
		HasMore:  hasMore,
		Located:  coords != nil,
	}, nil
}

// withinSearchBounds 先用经纬度索引筛选球冠包围框。精筛将公里数四舍五入至三位，
// 因此边框额外包含半米，并为浮点舍入保留余量。覆盖极点时经度没有约束。
func withinSearchBounds(q *db.Query, lon, lat, radiusKM float64) *db.Query {
	const degrees = 180 / math.Pi
	angle := (radiusKM + 0.000501) / 6371
	south, north := lat-angle*degrees, lat+angle*degrees
	q = q.WhereBetween("latitude", math.Max(-90, south), math.Min(90, north))
	if south <= -90 || north >= 90 {
		return q
	}
	span := math.Asin(math.Min(1, math.Sin(angle)/math.Cos(lat/degrees))) * degrees
	west, east := lon-span, lon+span
	if west < -180 {
		west += 360
	} else if east > 180 {
		east -= 360
	} else {
		return q.WhereBetween("longitude", west, east)
	}
	return q.WhereGroup(func(bounds *db.Query) *db.Query {
		return bounds.WhereGe("longitude", west).OrWhereLe("longitude", east)
	})
}

// GetDetail 读取指定启用站点的详情、有效公告及关联设备实时端口情况；未找到返回 sql.ErrNoRows。
func GetDetail(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, stationID uint64) (*Detail, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, err
		}
	}
	return GetDetailCtx(ctx, gw, stationID)
}

// GetDetailCtx 基于 ctx 携带的数据库连接读取指定启用站点的详情、有效公告及关联设备实时端口情况。
func GetDetailCtx(ctx context.Context, gw *serviceclient.Client, stationID uint64) (*Detail, error) {
	if stationID == 0 {
		return nil, ErrStationIDInvalid
	}
	row, err := selectStationCols(db.Table("station")).
		WhereNull("deleted_at").
		WhereEq("status", "active").
		WhereEq("id", stationID).
		First[stationScanEntity](ctx)
	if err != nil {
		return nil, err
	}

	ann, err := announcement.ListActiveCtx(ctx, 50, 0, &stationID)
	if err != nil {
		return nil, fmt.Errorf("站点公告暂时无法读取: %w", err)
	}
	devRows, err := loadStationDevices(ctx, []uint64{stationID})
	if err != nil {
		return nil, fmt.Errorf("站点设备暂时无法读取: %w", err)
	}
	views := buildRuntimeViews(ctx, gw, devRows)
	return &Detail{
		Station:       row.toStation(),
		Announcements: ann,
		Devices:       views,
	}, nil
}

func loadStationDevices(ctx context.Context, ids []uint64) ([]stationDeviceEntity, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return db.Table("device_meta").
		Select("station_id", "device_id").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereNull("deleted_at").
		WhereNe("status", "retired").
		WhereIn("station_id", ids).
		OrderBy("station_id").
		OrderBy("device_id").
		Get[stationDeviceEntity](ctx)
}

func buildRuntimeViews(ctx context.Context, gw *serviceclient.Client, devs []stationDeviceEntity) []Runtime {
	ids := make([]string, len(devs))
	for i, d := range devs {
		ids[i] = d.DeviceID
	}
	known := device.ReadSummaries(ctx, gw, ids)
	out := make([]Runtime, 0, len(devs))
	for _, d := range devs {
		sum, ok := known[d.DeviceID]
		var totalPtr, availPtr *uint64
		var lastHB *time.Time
		online := false
		if ok {
			online = sum.Online
			if sum.Ports != nil {
				tot := uint64(len(sum.Ports))
				totalPtr = &tot
				if d.Status == "enabled" {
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
			}
		}
		out = append(out, Runtime{
			Counts: Counts{
				AvailablePortCount: availPtr,
				TotalPortCount:     totalPtr,
			},
			DeviceID:         d.DeviceID,
			Status:           d.Status,
			LastHeartbeatAt:  lastHB,
			Online:           online,
			RuntimeAvailable: ok,
		})
	}
	return out
}
