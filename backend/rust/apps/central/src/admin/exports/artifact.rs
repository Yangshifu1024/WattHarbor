//! 受限目录中的导出文件与 Go 兼容的范围、脱敏和内容摘要凭据。

use std::{
    fs,
    io::{self, BufWriter, Read, Seek, SeekFrom, Write},
    path::{Path, PathBuf},
    sync::Arc,
};

use anyhow::{Context, Result, ensure};
#[cfg(unix)]
use cap_std::fs::{DirBuilderExt, OpenOptionsExt};
use cap_std::{
    ambient_authority,
    fs::{Dir, DirBuilder, File, OpenOptions},
};
use rust_xlsxwriter::Workbook;
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use tokio_util::sync::CancellationToken;

use super::{repo::Task, source::Resource};
use crate::scope::DataScope;

#[derive(Clone)]
pub(crate) struct Directory(Arc<PathBuf>);

impl Directory {
    pub(crate) fn new(path: Option<PathBuf>) -> Self {
        let path = path
            .filter(|path| !path.as_os_str().is_empty())
            .unwrap_or_else(|| std::env::temp_dir().join("wattharbor-exports"));
        Self(Arc::new(path))
    }

    pub(super) fn path(&self) -> &Path {
        &self.0
    }

    fn open(&self, create: bool) -> io::Result<Dir> {
        if create {
            let mut builder = fs::DirBuilder::new();
            builder.recursive(true);
            #[cfg(unix)]
            {
                use std::os::unix::fs::DirBuilderExt;
                builder.mode(0o700);
            }
            builder.create(self.path())?;
        }
        Dir::open_ambient_dir(self.path(), ambient_authority())
    }
}

#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct ScopeProof {
    #[serde(rename = "AdminUserID")]
    admin_user_id: u64,
    scope_type: String,
    #[serde(rename = "ScopeID")]
    scope_id: u64,
    #[serde(rename = "StationIDs")]
    station_ids: Option<Vec<u64>>,
    #[serde(rename = "VendorIDs")]
    vendor_ids: Option<Vec<u64>>,
    unrestricted: bool,
}

impl ScopeProof {
    fn effective(resource: &str, owner: u64, scope: &DataScope) -> Self {
        let stations = scope.station_ids();
        let vendors = if resource == "devices" {
            scope.vendor_ids()
        } else {
            &[]
        };
        Self {
            admin_user_id: owner,
            scope_type: String::new(),
            scope_id: 0,
            station_ids: (!stations.is_empty()).then(|| stations.to_vec()),
            vendor_ids: (!vendors.is_empty()).then(|| vendors.to_vec()),
            unrestricted: scope.unrestricted || (stations.is_empty() && vendors.is_empty()),
        }
    }
}

#[derive(Serialize, Deserialize)]
struct Proof {
    version: u32,
    task_no: String,
    resource: String,
    format: String,
    requested_by: u64,
    row_count: u32,
    scope: ScopeProof,
    masked_columns: Vec<String>,
    sha256: String,
}

pub(super) fn names(task: &Task, cleanup: bool) -> Result<(String, String)> {
    let stem = task.task_no.strip_prefix("EXP").unwrap_or_default();
    ensure!(
        (1..=32).contains(&stem.len())
            && stem
                .bytes()
                .all(|byte| matches!(byte, b'0'..=b'9'| b'A'..=b'F')),
        "导出文件不可用，请重新导出"
    );
    let extension = match task.file_format.as_str() {
        "" | "csv" => "csv",
        "xlsx" => "xlsx",
        "pdf" if cleanup => "pdf",
        _ => anyhow::bail!("导出格式不可用"),
    };
    Ok((
        format!("{}.{extension}", task.task_no),
        format!("{}.scope.json", task.task_no),
    ))
}

pub(super) struct Document {
    pub headers: &'static [(&'static str, &'static str)],
    pub rows: Vec<Vec<String>>,
    proof: Proof,
    names: (String, String),
}

impl Document {
    pub(super) fn new(
        task: &Task,
        resource: &Resource,
        scope: &DataScope,
        masks: &[String],
        rows: Vec<Vec<String>>,
    ) -> Result<Self> {
        let proof = Proof {
            version: 1,
            task_no: task.task_no.clone(),
            resource: task.resource.clone(),
            format: task.file_format.clone(),
            requested_by: task.requested_by,
            row_count: u32::try_from(rows.len())?,
            scope: ScopeProof::effective(resource.name, task.requested_by, scope),
            masked_columns: resource
                .columns
                .iter()
                .filter(|(_, column)| masks.iter().any(|mask| mask == column))
                .map(|(_, column)| (*column).into())
                .collect(),
            sha256: String::new(),
        };
        Ok(Self {
            headers: resource.columns,
            rows,
            proof,
            names: names(task, false)?,
        })
    }

    /// 内容和凭据在同目录先写临时文件。调用方持有任务锁，两个重命名结束后才允许提交状态。
    pub(super) fn write(
        mut self,
        directory: &Directory,
        stop: &CancellationToken,
    ) -> Result<PathBuf> {
        cancelled(stop)?;
        let root = directory.open(true).context("打开导出根目录")?;
        let mut builder = DirBuilder::new();
        #[cfg(unix)]
        builder.mode(0o700);
        match root.create_dir_with("v1", &builder) {
            Ok(()) => {}
            Err(cause) if cause.kind() == io::ErrorKind::AlreadyExists => {}
            Err(cause) => return Err(cause.into()),
        }
        let output = root.open_dir("v1")?;
        let (name, proof) = &self.names;
        let partial = format!("{name}.partial");
        let proof_partial = format!("{proof}.partial");
        let mut data = fresh(&output, &partial)?;
        match self.proof.format.as_str() {
            "" | "csv" => csv(&mut data, self.headers, &self.rows, stop)?,
            "xlsx" => xlsx(&mut data, self.headers, &self.rows, stop)?,
            _ => anyhow::bail!("导出格式不可用"),
        }
        data.sync_all()?;
        drop(data);
        let mut data = output.open(&partial)?;
        self.proof.sha256 = digest(&mut data, stop)?;
        drop(data);
        let mut marker = fresh(&output, &proof_partial)?;
        serde_json::to_writer(&mut marker, &self.proof)?;
        marker.sync_all()?;
        drop(marker);
        cancelled(stop)?;
        output.rename(&partial, &output, name)?;
        output.rename(&proof_partial, &output, proof)?;
        Ok(directory.path().join("v1").join(name))
    }
}

fn fresh(directory: &Dir, name: &str) -> io::Result<File> {
    remove_if_present(directory, name)?;
    let mut options = OpenOptions::new();
    options.create_new(true).write(true);
    #[cfg(unix)]
    options.mode(0o600);
    directory.open_with(name, &options)
}

pub(super) fn remove(directory: &Directory, task: &Task) -> Result<()> {
    let root = match directory.open(false) {
        Ok(root) => root,
        Err(cause) if cause.kind() == io::ErrorKind::NotFound => return Ok(()),
        Err(cause) => return Err(cause.into()),
    };
    let (name, proof) = names(task, true)?;
    for directory in [Path::new(""), Path::new("v1")] {
        for item in [
            &name,
            &proof,
            &format!("{name}.partial"),
            &format!("{proof}.partial"),
        ] {
            remove_if_present(&root, directory.join(item))?;
        }
    }
    Ok(())
}

fn remove_if_present(dir: &Dir, path: impl AsRef<Path>) -> io::Result<()> {
    match dir.remove_file(path) {
        Err(cause) if cause.kind() == io::ErrorKind::NotFound => Ok(()),
        other => other,
    }
}

fn cancelled(stop: &CancellationToken) -> io::Result<()> {
    if stop.is_cancelled() {
        Err(io::Error::new(io::ErrorKind::Interrupted, "导出请求已取消"))
    } else {
        Ok(())
    }
}

fn digest(file: &mut File, stop: &CancellationToken) -> io::Result<String> {
    let mut buffer = [0_u8; 32 * 1024];
    let mut hash = Sha256::new();
    loop {
        cancelled(stop)?;
        let count = file.read(&mut buffer)?;
        if count == 0 {
            break;
        }
        hash.update(&buffer[..count]);
    }
    Ok(hex::encode(hash.finalize()))
}

fn safe_cell(value: &str) -> std::borrow::Cow<'_, str> {
    if value.starts_with(['=', '+', '-', '@']) && value.parse::<f64>().is_err() {
        format!("'{value}").into()
    } else {
        value.into()
    }
}

fn csv(
    file: &mut File,
    headers: &[(&str, &str)],
    rows: &[Vec<String>],
    stop: &CancellationToken,
) -> Result<()> {
    let mut out = BufWriter::new(file);
    csv_line(&mut out, headers.iter().map(|(title, _)| (*title).into()))?;
    for row in rows {
        cancelled(stop)?;
        csv_line(&mut out, row.iter().map(|value| safe_cell(value)))?;
    }
    out.flush()?;
    Ok(())
}

fn csv_line<'a>(
    out: &mut impl Write,
    cells: impl Iterator<Item = std::borrow::Cow<'a, str>>,
) -> io::Result<()> {
    for (i, cell) in cells.enumerate() {
        if i != 0 {
            out.write_all(b",")?;
        }
        if cell.contains([',', '"', '\r', '\n'])
            || cell == "\\."
            || cell.chars().next().is_some_and(char::is_whitespace)
        {
            out.write_all(b"\"")?;
            out.write_all(cell.replace('"', "\"\"").as_bytes())?;
            out.write_all(b"\"")?;
        } else {
            out.write_all(cell.as_bytes())?;
        }
    }
    out.write_all(b"\n")
}

fn xlsx(
    file: &mut File,
    headers: &[(&str, &str)],
    rows: &[Vec<String>],
    stop: &CancellationToken,
) -> Result<()> {
    let mut book = Workbook::new();
    let sheet = book.add_worksheet();
    for (col, (title, _)) in headers.iter().enumerate() {
        sheet.write_string(0, u16::try_from(col)?, *title)?;
    }
    for (row, cells) in rows.iter().enumerate() {
        cancelled(stop)?;
        let row = u32::try_from(row)? + 1;
        for (col, value) in cells.iter().enumerate() {
            sheet.write_string(row, u16::try_from(col)?, safe_cell(value))?;
        }
    }
    book.save_to_writer(Cancellable { file, stop })?;
    Ok(())
}

struct Cancellable<'a> {
    file: &'a mut File,
    stop: &'a CancellationToken,
}

impl Write for Cancellable<'_> {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        cancelled(self.stop)?;
        self.file.write(buf)
    }
    fn flush(&mut self) -> io::Result<()> {
        cancelled(self.stop)?;
        self.file.flush()
    }
}

impl Seek for Cancellable<'_> {
    fn seek(&mut self, pos: SeekFrom) -> io::Result<u64> {
        cancelled(self.stop)?;
        self.file.seek(pos)
    }
}

pub(super) struct Opened {
    pub file: std::fs::File,
    pub name: String,
    pub size: u64,
    pub modified: Option<std::time::SystemTime>,
    pub mime: &'static str,
}

/// 根目录旧文件缺少凭据时，只允许全局且无需脱敏的账号读取。
pub(super) fn verified(
    directory: &Directory,
    task: &Task,
    resource: &Resource,
    scope: &DataScope,
    masks: &[String],
    stop: &CancellationToken,
) -> Result<Opened, super::generate::Error> {
    use super::generate::Error;
    const INVALID: Error = Error::State("导出文件不可用，请重新导出");
    let (name, proof_name) = names(task, false).map_err(|_| INVALID)?;
    let saved = task
        .file_path
        .as_deref()
        .ok_or(Error::State("导出尚未完成"))?;
    let versioned = Path::new(saved) == directory.path().join("v1").join(&name);
    if !versioned && Path::new(saved) != directory.path().join(&name) {
        return Err(INVALID);
    }
    let io = |cause: io::Error| Error::Io(cause.into());
    let root = directory.open(false).map_err(io)?;
    let files = if versioned {
        root.open_dir("v1").map_err(io)?
    } else {
        root
    };
    if !files.metadata(&name).map_err(io)?.is_file() {
        return Err(INVALID);
    }
    let mut data = files.open(&name).map_err(io)?;
    let stat = data.metadata().map_err(io)?;
    if !stat.is_file() {
        return Err(INVALID);
    }
    let current = ScopeProof::effective(resource.name, task.requested_by, scope);
    let required_masks = resource
        .columns
        .iter()
        .filter_map(|(_, column)| masks.iter().any(|mask| mask == column).then_some(*column));
    match files.metadata(&proof_name) {
        Err(cause) if cause.kind() == io::ErrorKind::NotFound => {
            if versioned {
                return Err(INVALID);
            }
            if !current.unrestricted {
                return Err(Error::Forbidden("旧导出缺少范围凭据，请重新导出"));
            }
            if required_masks.count() != 0 {
                return Err(Error::Forbidden("当前脱敏规则已变化，请重新导出"));
            }
        }
        Err(cause) => return Err(io(cause)),
        Ok(stat) => {
            if !stat.is_file() {
                return Err(INVALID);
            }
            let marker = files.open(&proof_name).map_err(io)?;
            if !marker.metadata().map_err(io)?.is_file() {
                return Err(INVALID);
            }
            const LIMIT: u64 = 64 << 10;
            let mut encoded = Vec::new();
            marker
                .take(LIMIT + 1)
                .read_to_end(&mut encoded)
                .map_err(io)?;
            if encoded.len() as u64 > LIMIT {
                return Err(INVALID);
            }
            let proof: Proof = serde_json::from_slice(&encoded).map_err(|_| INVALID)?;
            if proof.version != 1
                || proof.task_no != task.task_no
                || proof.resource != task.resource
                || proof.format != task.file_format
                || proof.requested_by != task.requested_by
                || proof.row_count != task.row_count
            {
                return Err(INVALID);
            }
            if !current.covers(&proof.scope) {
                return Err(Error::Forbidden("当前数据范围无权下载该导出"));
            }
            for column in required_masks {
                if !proof.masked_columns.iter().any(|masked| masked == column) {
                    return Err(Error::Forbidden("当前脱敏规则已变化，请重新导出"));
                }
            }
            if digest(&mut data, stop).map_err(io)? != proof.sha256 {
                return Err(INVALID);
            }
            data.seek(SeekFrom::Start(0)).map_err(io)?;
        }
    }
    let mime = if task.file_format == "xlsx" {
        "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
    } else {
        "text/csv; charset=utf-8"
    };
    Ok(Opened {
        file: data.into_std(),
        name,
        size: stat.len(),
        modified: stat.modified().ok().map(|at| at.into_std()),
        mime,
    })
}

impl ScopeProof {
    fn covers(&self, saved: &Self) -> bool {
        fn dim(current: Option<&[u64]>, saved: Option<&[u64]>) -> bool {
            let current = current.unwrap_or_default();
            let saved = saved.unwrap_or_default();
            current.is_empty() || (!saved.is_empty() && saved.iter().all(|id| current.contains(id)))
        }
        self.unrestricted
            || !saved.unrestricted
                && dim(self.station_ids.as_deref(), saved.station_ids.as_deref())
                && dim(self.vendor_ids.as_deref(), saved.vendor_ids.as_deref())
    }
}
