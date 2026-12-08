package exports

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"

	"wattharbor/internal/core/scope"
)

// Directory 管理导出文件的持久化根目录（默认系统临时目录下 wattharbor-exports）。
type Directory struct {
	root string
}

// NewDirectory 创建导出文件存储目录句柄；传入空值时回退到系统临时目录。
func NewDirectory(path string) *Directory {
	p := strings.TrimSpace(path)
	if p == "" {
		p = filepath.Join(os.TempDir(), "wattharbor-exports")
	}
	return &Directory{root: p}
}

// Path 返回导出根目录路径字符串。
func (d *Directory) Path() string {
	return d.root
}

// ScopeProof 记录导出产物签发时有效的数据范围凭据（兼容旧 Go/Rust `.scope.json` 结构）。
type ScopeProof struct {
	AdminUserID  uint64   `json:"AdminUserID"`
	ScopeType    string   `json:"ScopeType"`
	ScopeID      uint64   `json:"ScopeID"`
	StationIDs   []uint64 `json:"StationIDs"`
	VendorIDs    []uint64 `json:"VendorIDs"`
	Unrestricted bool     `json:"Unrestricted"`
}

func effectiveScopeProof(resName string, owner uint64, ds scope.DataScope) ScopeProof {
	stations := ds.StationIDs()
	var vendors []uint64
	if resName == "devices" {
		vendors = ds.VendorIDs()
	}
	var stPtr, vdPtr []uint64
	if len(stations) > 0 {
		stPtr = stations
	}
	if len(vendors) > 0 {
		vdPtr = vendors
	}
	return ScopeProof{
		AdminUserID:  owner,
		StationIDs:   stPtr,
		VendorIDs:    vdPtr,
		Unrestricted: ds.Unrestricted || (len(stations) == 0 && len(vendors) == 0),
	}
}

func (p ScopeProof) covers(saved ScopeProof) bool {
	if p.Unrestricted {
		return true
	}
	if saved.Unrestricted {
		return false
	}
	return dimCovers(p.StationIDs, saved.StationIDs) && dimCovers(p.VendorIDs, saved.VendorIDs)
}

func dimCovers(current, saved []uint64) bool {
	if len(current) == 0 {
		return true
	}
	if len(saved) == 0 {
		return false
	}
	for _, id := range saved {
		if !slices.Contains(current, id) {
			return false
		}
	}
	return true
}

// Proof 描述持久化在 `<task_no>.scope.json` 的导出完整性与权限防篡改凭据。
type Proof struct {
	Version       uint32     `json:"version"`
	TaskNo        string     `json:"task_no"`
	Resource      string     `json:"resource"`
	Format        string     `json:"format"`
	RequestedBy   uint64     `json:"requested_by"`
	RowCount      uint32     `json:"row_count"`
	Scope         ScopeProof `json:"scope"`
	MaskedColumns []string   `json:"masked_columns"`
	SHA256        string     `json:"sha256"`
}

// TaskNames 校验任务号格式并生成安全的产物名与凭据名（清理阶段允许已退役 pdf 扩展名）。
func TaskNames(task *Task, cleanup bool) (dataName, proofName string, err error) {
	if task == nil || !strings.HasPrefix(task.TaskNo, "EXP") {
		return "", "", errors.New("导出文件不可用，请重新导出")
	}
	stem := strings.TrimPrefix(task.TaskNo, "EXP")
	if len(stem) < 1 || len(stem) > 32 {
		return "", "", errors.New("导出文件不可用，请重新导出")
	}
	for i := 0; i < len(stem); i++ {
		b := stem[i]
		if !((b >= '0' && b <= '9') || (b >= 'A' && b <= 'F')) {
			return "", "", errors.New("导出文件不可用，请重新导出")
		}
	}
	var ext string
	switch task.FileFormat {
	case "", "csv":
		ext = "csv"
	case "xlsx":
		ext = "xlsx"
	case "pdf":
		if !cleanup {
			return "", "", errors.New("导出格式不可用")
		}
		ext = "pdf"
	default:
		return "", "", errors.New("导出格式不可用")
	}
	return task.TaskNo + "." + ext, task.TaskNo + ".scope.json", nil
}

// Document 封装待渲染的导出表格及其 `.scope.json` 凭据上下文。
type Document struct {
	Columns   []Column
	Rows      [][]string
	Proof     Proof
	DataName  string
	ProofName string
}

// NewDocument 构造带范围和脱敏清单的导出文档对象。
func NewDocument(task *Task, res *Resource, ds scope.DataScope, masks []string, rows [][]string) (*Document, error) {
	dataName, proofName, err := TaskNames(task, false)
	if err != nil {
		return nil, err
	}
	var masked []string
	for _, c := range res.Columns {
		if slices.Contains(masks, c.Field) {
			masked = append(masked, c.Field)
		}
	}
	if masked == nil {
		masked = make([]string, 0)
	}
	return &Document{
		Columns: res.Columns,
		Rows:    rows,
		Proof: Proof{
			Version:       1,
			TaskNo:        task.TaskNo,
			Resource:      task.Resource,
			Format:        task.FileFormat,
			RequestedBy:   task.RequestedBy,
			RowCount:      uint32(len(rows)),
			Scope:         effectiveScopeProof(res.Name, task.RequestedBy, ds),
			MaskedColumns: masked,
		},
		DataName:  dataName,
		ProofName: proofName,
	}, nil
}

// Write 将 CSV/XLSX 内容与 `.scope.json` 原子写入 `EXPORT_DIR/v1`，并返回完整文件路径；若 ctx 取消则中止并清理。
func (d *Document) Write(ctx context.Context, dir *Directory) (string, error) {
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	v1Dir := filepath.Join(dir.Path(), "v1")
	if err := os.MkdirAll(v1Dir, 0o700); err != nil {
		return "", fmt.Errorf("创建导出目录失败: %w", err)
	}
	root, err := os.OpenRoot(v1Dir)
	if err != nil {
		return "", fmt.Errorf("打开导出根目录失败: %w", err)
	}
	defer func() { _ = root.Close() }()

	partialData := d.DataName + ".partial"
	partialProof := d.ProofName + ".partial"
	_ = root.Remove(partialData)
	_ = root.Remove(partialProof)

	f, err := root.OpenFile(partialData, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	var writeErr error
	switch d.Proof.Format {
	case "", "csv":
		writeErr = writeCSV(ctx, f, d.Columns, d.Rows)
	case "xlsx":
		writeErr = writeXLSX(ctx, f, d.Columns, d.Rows)
	default:
		writeErr = errors.New("导出格式不可用")
	}
	if syncErr := f.Sync(); writeErr == nil && syncErr != nil {
		writeErr = syncErr
	}
	_ = f.Close()
	if writeErr != nil {
		_ = root.Remove(partialData)
		return "", writeErr
	}

	readBack, err := root.Open(partialData)
	if err != nil {
		_ = root.Remove(partialData)
		return "", err
	}
	sumHex, err := hashFileSHA256(ctx, readBack)
	_ = readBack.Close()
	if err != nil {
		_ = root.Remove(partialData)
		return "", err
	}
	d.Proof.SHA256 = sumHex

	proofBytes, err := json.Marshal(d.Proof)
	if err != nil {
		_ = root.Remove(partialData)
		return "", err
	}
	pf, err := root.OpenFile(partialProof, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		_ = root.Remove(partialData)
		return "", err
	}
	_, pfWriteErr := pf.Write(proofBytes)
	if syncErr := pf.Sync(); pfWriteErr == nil && syncErr != nil {
		pfWriteErr = syncErr
	}
	_ = pf.Close()
	if pfWriteErr != nil {
		_ = root.Remove(partialData)
		_ = root.Remove(partialProof)
		return "", pfWriteErr
	}

	if ctx.Err() != nil {
		_ = root.Remove(partialData)
		_ = root.Remove(partialProof)
		return "", ctx.Err()
	}
	if err := root.Rename(partialData, d.DataName); err != nil {
		return "", err
	}
	if err := root.Rename(partialProof, d.ProofName); err != nil {
		return "", err
	}
	return filepath.Join(v1Dir, d.DataName), nil
}

// SafeCell 对可能被电子表格解释为公式的前缀字符串添加单引号转义（纯数值除外）。
func SafeCell(val string) string {
	if val == "" {
		return val
	}
	switch val[0] {
	case '=', '+', '-', '@':
		if _, err := strconv.ParseFloat(val, 64); err != nil {
			return "'" + val
		}
	}
	return val
}

func writeCSV(ctx context.Context, w io.Writer, cols []Column, rows [][]string) error {
	var buf bytes.Buffer
	titles := make([]string, len(cols))
	for i, c := range cols {
		titles[i] = c.Title
	}
	writeCSVLine(&buf, titles)
	if _, err := w.Write(buf.Bytes()); err != nil {
		return err
	}
	for _, r := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		buf.Reset()
		cells := make([]string, len(r))
		for i, v := range r {
			cells[i] = SafeCell(v)
		}
		writeCSVLine(&buf, cells)
		if _, err := w.Write(buf.Bytes()); err != nil {
			return err
		}
	}
	return nil
}

func writeCSVLine(buf *bytes.Buffer, cells []string) {
	for i, c := range cells {
		if i > 0 {
			buf.WriteByte(',')
		}
		needsQuote := c == `\.` || strings.ContainsAny(c, ",\"\r\n")
		if !needsQuote && len(c) > 0 {
			r := []rune(c)[0]
			if r == ' ' || r == '\t' || r == '\v' || r == '\f' {
				needsQuote = true
			}
		}
		if needsQuote {
			buf.WriteByte('"')
			buf.WriteString(strings.ReplaceAll(c, `"`, `""`))
			buf.WriteByte('"')
		} else {
			buf.WriteString(c)
		}
	}
	buf.WriteByte('\n')
}

func writeXLSX(ctx context.Context, w io.Writer, cols []Column, rows [][]string) error {
	book := excelize.NewFile()
	defer func() { _ = book.Close() }()

	sheet := book.GetSheetName(0)
	header := make([]any, len(cols))
	for i, c := range cols {
		header[i] = c.Title
	}
	if err := book.SetSheetRow(sheet, "A1", &header); err != nil {
		return err
	}
	for idx, r := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cellName, err := excelize.CoordinatesToCellName(1, idx+2)
		if err != nil {
			return err
		}
		vals := make([]any, len(r))
		for i, v := range r {
			vals[i] = SafeCell(v)
		}
		if err := book.SetSheetRow(sheet, cellName, &vals); err != nil {
			return err
		}
	}
	return book.Write(w)
}

func hashFileSHA256(ctx context.Context, r io.Reader) (string, error) {
	buf := make([]byte, 32*1024)
	h := sha256.New()
	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		n, err := r.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// OpenedArtifact 描述已完成范围/脱敏/摘要校验并保持打开状态的导出文件句柄。
type OpenedArtifact struct {
	File     *os.File
	Name     string
	Size     int64
	Modified time.Time
	Mime     string
}

// OpenVerified 核验任务元数据、数据范围覆盖、脱敏列兼容性与文件 SHA-256 摘要，返回只读打开句柄。
func OpenVerified(ctx context.Context, dir *Directory, task *Task, res *Resource, ds scope.DataScope, masks []string) (*OpenedArtifact, error) {
	invalidErr := ErrInvalidArtifact
	dataName, proofName, err := TaskNames(task, false)
	if err != nil {
		return nil, invalidErr
	}
	if task.FilePath == nil || *task.FilePath == "" {
		return nil, &StateError{Message: "导出尚未完成"}
	}
	v1Expected := filepath.Join(dir.Path(), "v1", dataName)
	legacyExpected := filepath.Join(dir.Path(), dataName)
	versioned := *task.FilePath == v1Expected
	if !versioned && *task.FilePath != legacyExpected {
		return nil, invalidErr
	}
	openDir := dir.Path()
	if versioned {
		openDir = filepath.Join(dir.Path(), "v1")
	}
	root, err := os.OpenRoot(openDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	stat, err := root.Stat(dataName)
	if err != nil || !stat.Mode().IsRegular() {
		if err != nil {
			return nil, invalidErr
		}
		return nil, invalidErr
	}
	dataFile, err := root.Open(dataName)
	if err != nil {
		return nil, err
	}

	closeOnErr := true
	defer func() {
		if closeOnErr {
			_ = dataFile.Close()
		}
	}()

	curScope := effectiveScopeProof(res.Name, task.RequestedBy, ds)
	var reqMasks []string
	for _, c := range res.Columns {
		if slices.Contains(masks, c.Field) {
			reqMasks = append(reqMasks, c.Field)
		}
	}

	proofStat, pErr := root.Stat(proofName)
	if errors.Is(pErr, os.ErrNotExist) {
		if versioned {
			return nil, invalidErr
		}
		if !curScope.Unrestricted {
			return nil, &ForbiddenError{Message: "旧导出缺少范围凭据，请重新导出"}
		}
		if len(reqMasks) > 0 {
			return nil, &ForbiddenError{Message: "当前脱敏规则已变化，请重新导出"}
		}
	} else if pErr != nil {
		return nil, pErr
	} else {
		if !proofStat.Mode().IsRegular() || proofStat.Size() > (64<<10) {
			return nil, invalidErr
		}
		pf, err := root.Open(proofName)
		if err != nil {
			return nil, err
		}
		rawProof, err := io.ReadAll(io.LimitReader(pf, (64<<10)+1))
		_ = pf.Close()
		if err != nil || len(rawProof) > (64<<10) {
			return nil, invalidErr
		}
		var proof Proof
		if err := json.Unmarshal(rawProof, &proof); err != nil {
			return nil, invalidErr
		}
		if proof.Version != 1 ||
			proof.TaskNo != task.TaskNo ||
			proof.Resource != task.Resource ||
			proof.Format != task.FileFormat ||
			proof.RequestedBy != task.RequestedBy ||
			proof.RowCount != task.RowCount {
			return nil, invalidErr
		}
		if !curScope.covers(proof.Scope) {
			return nil, &ForbiddenError{Message: "当前数据范围无权下载该导出"}
		}
		for _, m := range reqMasks {
			if !slices.Contains(proof.MaskedColumns, m) {
				return nil, &ForbiddenError{Message: "当前脱敏规则已变化，请重新导出"}
			}
		}
		actualSHA, err := hashFileSHA256(ctx, dataFile)
		if err != nil {
			return nil, err
		}
		if actualSHA != proof.SHA256 {
			return nil, invalidErr
		}
		if _, err := dataFile.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
	}

	mime := "text/csv; charset=utf-8"
	if task.FileFormat == "xlsx" {
		mime = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	}
	closeOnErr = false
	return &OpenedArtifact{
		File:     dataFile,
		Name:     dataName,
		Size:     stat.Size(),
		Modified: stat.ModTime().UTC(),
		Mime:     mime,
	}, nil
}

// RemoveArtifacts 清理指定任务在导出目录与 v1 子目录下的产物、凭据及残留临时文件。
func RemoveArtifacts(dir *Directory, task *Task) error {
	if _, err := os.Stat(dir.Path()); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	dataName, proofName, err := TaskNames(task, true)
	if err != nil {
		return err
	}
	for _, sub := range []string{dir.Path(), filepath.Join(dir.Path(), "v1")} {
		root, oErr := os.OpenRoot(sub)
		if errors.Is(oErr, os.ErrNotExist) {
			continue
		}
		if oErr != nil {
			return oErr
		}
		for _, item := range []string{dataName, proofName, dataName + ".partial", proofName + ".partial"} {
			if rErr := root.Remove(item); rErr != nil && !errors.Is(rErr, os.ErrNotExist) {
				_ = root.Close()
				return rErr
			}
		}
		_ = root.Close()
	}
	return nil
}
