//! DC589 模拟器状态文件，以及 Go `Snapshot` 单向导入。

use std::{
    fs::{self, File, OpenOptions},
    io::{self, Write},
    path::{Path, PathBuf},
    sync::Arc,
};

use anyhow::{Context, Result, ensure};
use base64::{Engine, engine::general_purpose::STANDARD};
use protocol_dc589::{
    ConfigTable, DeviceIdentity, FAULT, Frame, LOCAL_START, POWER_CONTROL_FAILURE, Parameters,
    decode, encode, fault_port, local_start_port,
};
use serde::{Deserialize, Serialize};

use crate::dc589::{
    cards::{CardStatus, Cards},
    health::{Health, Sensors},
    settings::Settings,
};

use super::Quota;
use super::{
    ActiveCharge, Authorization, Charging, ChargingRules, Detection, Duration, Instant,
    NANOS_PER_SECOND, OffsetDateTime, PendingReport, PortView,
};

/// 板号与固件身份。字段拼写沿用 Go，导入后仍能注册同一设备身份。
#[derive(Clone, Deserialize, Serialize)]
pub(in crate::dc589) struct Identity {
    /// 该状态所属的 16 位十进制板号。
    #[serde(rename = "BoardID")]
    pub(in crate::dc589) board_id: String,
    /// 八字节硬件版本。
    #[serde(rename = "HardwareVersion")]
    pub(in crate::dc589) hardware_version: String,
    /// 八字节软件标识。
    #[serde(rename = "SoftwareID")]
    pub(in crate::dc589) software_id: String,
    /// 软件版本原值。
    #[serde(rename = "SoftwareVersion")]
    pub(in crate::dc589) software_version: u16,
    /// 16 字符的通信模块编号。
    #[serde(rename = "ModuleID")]
    pub(in crate::dc589) module_id: String,
    /// 20 字符的 SIM 编号。
    #[serde(rename = "SIM")]
    pub(in crate::dc589) sim: String,
    /// 心跳和注册的信号值。
    #[serde(rename = "Signal")]
    pub(in crate::dc589) signal: u8,
}

impl Identity {
    /// 将持有的设备身份借用给纯协议编解码。
    pub(in crate::dc589) fn wire(&self) -> DeviceIdentity<'_> {
        DeviceIdentity {
            board_id: &self.board_id,
            hardware_version: &self.hardware_version,
            software_id: &self.software_id,
            software_version: self.software_version,
            module_id: &self.module_id,
            sim: &self.sim,
            signal: self.signal,
        }
    }
}

/// Rust 状态文件格式。TCP 连接、BC 等待时间和本进程的单调时钟不进入文件。
#[derive(Deserialize, Serialize)]
pub(in crate::dc589) struct SavedBoard {
    /// 状态格式版本。当前为 1。
    version: u8,
    /// 注册和心跳使用的设备信息。
    identity: Identity,
    /// 写入检查点的 UTC 时间，用于计算停机时长。
    #[serde(with = "time::serde::rfc3339")]
    saved_at: OffsetDateTime,
    /// 端口编号从 1 开始，保存物理状态、功率、故障与贴卡。
    ports: Vec<PortView>,
    /// 该板当前未结束的订单与检查点计量。
    active: Vec<SavedCharge>,
    /// 端口及其已完成的 BCD 订单号，用于拒绝迟到启动。
    completed: Vec<(u8, [u8; 8])>,
    /// 整机传感器读数与阈值。旧 Rust 文件使用默认值。
    #[serde(default)]
    sensors: Sensors,
    /// 本地扣费金额与平台卡状态缓存。旧 Rust 文件补上默认值。
    #[serde(default)]
    cards: Cards,
    /// 保存含音量及面板密码的完整参数，旧 Rust 快照由传感器及本地卡金额构造。
    #[serde(default)]
    raw_config: Option<Vec<u8>>,
    /// E0 设置的移除检测阈值，单位 0.1 W。旧快照默认为 0。
    #[serde(default)]
    remove_power_deciwatts: u16,
    /// 含 XOR 的完整 B4、BB 和 C0 字节。恢复后无需重算即可发送同一帧。
    pending: Vec<Vec<u8>>,
}

/// 原始订单、授权和已累计时间及能量。
#[derive(Deserialize, Serialize)]
struct SavedCharge {
    /// 匹配重复 B7 的订单信息。
    authorization: Authorization,
    /// 时间或电量的自然停止额度。
    quota: Quota,
    /// 设备实际使用的原始起充时间。
    #[serde(with = "time::serde::rfc3339")]
    started_at: OffsetDateTime,
    /// 自起充通过的时长，包含过去停机时长。
    elapsed: Duration,
    /// 写入检查点前累计的能量，单位 0.1 W·ns。
    energy: u128,
    /// 已上报的最高有效功率，单位 0.1 W。
    peak: u16,
    /// 已应用的档位，之前的 Rust 快照按第一档恢复。
    #[serde(default = "first_band")]
    band: u8,
    /// 检查点前的连续移除时间，None 表示条件未成立。
    #[serde(default)]
    removed_for: Option<Duration>,
    /// 检查点前的连续浮充时间。
    #[serde(default)]
    floating_for: Option<Duration>,
}

/// 没有档位字段的旧 Rust 活动订单从第一档恢复。
fn first_band() -> u8 {
    1
}

/// 状态文件路径与独占锁。锁文件位于目标的同目录，以便原子替换后继续持锁。
pub(in crate::dc589) struct StateFile {
    /// 正式 JSON 文件，只有完整检查点才会替换它。
    path: PathBuf,
    /// 持有文件描述符即持有锁，同一 Rust 状态文件只允许一个写入进程。
    lock: Arc<File>,
}

/// 状态保存失败时退出模拟器，避免在未写入状态的情况下应答设备命令。
#[derive(Debug, thiserror::Error)]
#[error("保存模拟器状态失败：{0:#}")]
pub(in crate::dc589) struct SaveError(#[source] anyhow::Error);

impl StateFile {
    /// 取得相邻锁文件的独占锁，再读取已有 JSON。空状态文件和锁冲突都会返回错误。
    pub(in crate::dc589) fn open(path: &Path) -> Result<Self> {
        let mut lock_path = path.as_os_str().to_os_string();
        lock_path.push(".lock");
        let lock = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(false)
            .open(&lock_path)
            .context("打开模拟器状态锁失败")?;
        lock.try_lock()
            .context("无法锁定模拟器状态，可能已有其他模拟器在使用")?;
        Ok(Self {
            path: path.to_owned(),
            lock: Arc::new(lock),
        })
    }

    /// 已有 Rust 检查点优先。目标不存在时可导入指定 Go 文件，源文件仅供读取。
    pub(in crate::dc589) fn load(&self, import: Option<&Path>) -> Result<Option<SavedBoard>> {
        match fs::read(&self.path) {
            Ok(raw) => Ok(Some(
                serde_json::from_slice(&raw).context("读取 Rust 模拟器状态失败")?,
            )),
            Err(err) if err.kind() == io::ErrorKind::NotFound => {
                import.map(SavedBoard::import_go).transpose()
            }
            Err(err) => Err(err).context("打开 Rust 模拟器状态文件失败"),
        }
    }

    /// 在阻塞池同步和原子替换文件。设备循环等待完成后才会发送后续应答。
    pub(in crate::dc589) async fn save(&self, state: SavedBoard) -> Result<(), SaveError> {
        let path = self.path.clone();
        let lock = Arc::clone(&self.lock);
        tokio::task::spawn_blocking(move || {
            // SIGTERM 可取消设备循环，但替换完成前仍由写入线程持锁。
            let _guard = lock;
            write_checkpoint(&path, &state)
        })
        .await
        .context("等待状态写入任务失败")
        .and_then(|result| result)
        .map_err(SaveError)
    }
}

/// 先同步同目录临时文件，再替换正式路径。在 Unix 上同步目录项。
fn write_checkpoint(path: &Path, state: &SavedBoard) -> Result<()> {
    let directory = path
        .parent()
        .filter(|path| !path.as_os_str().is_empty())
        .unwrap_or(Path::new("."));
    let mut temporary =
        tempfile::NamedTempFile::new_in(directory).context("创建临时状态文件失败")?;
    serde_json::to_writer(&mut temporary, state).context("序列化模拟器状态失败")?;
    temporary.write_all(b"\n")?;
    temporary
        .as_file()
        .sync_all()
        .context("同步临时状态文件失败")?;
    persist_checkpoint(temporary, path)?;
    #[cfg(unix)]
    File::open(directory)?
        .sync_all()
        .context("同步状态目录失败")?;
    Ok(())
}

/// 将已刷盘的临时状态文件替换到目标路径。
///
/// Windows 上其他进程（如监控、备份或并发测试读取）短暂打开目标文件句柄时，
/// `MoveFileExW` 会返回 `ERROR_ACCESS_DENIED (5)` 或 `ERROR_SHARING_VIOLATION (32)`。
/// 仅在目标不是目录且属于此类瞬态共享冲突时短退避重试，避免误终止模拟器进程。
fn persist_checkpoint(mut temporary: tempfile::NamedTempFile, path: &Path) -> Result<()> {
    const MAX_ATTEMPTS: usize = 10;
    const RETRY_DELAY: Duration = Duration::from_millis(10);

    for attempt in 0..MAX_ATTEMPTS {
        match temporary.persist(path) {
            Ok(_) => return Ok(()),
            Err(err)
                if attempt + 1 < MAX_ATTEMPTS
                    && is_transient_persist_conflict(&err.error, path) =>
            {
                temporary = err.file;
                std::thread::sleep(RETRY_DELAY);
            }
            Err(err) => return Err(err).context("替换模拟器状态文件失败"),
        }
    }
    unreachable!("MAX_ATTEMPTS 恒大于 0")
}

/// 判定 `persist` 错误是否属于可短退避恢复的瞬态文件句柄共享冲突。
fn is_transient_persist_conflict(error: &io::Error, path: &Path) -> bool {
    if path.is_dir() {
        return false;
    }
    matches!(
        error.kind(),
        io::ErrorKind::PermissionDenied | io::ErrorKind::WouldBlock
    ) || matches!(error.raw_os_error(), Some(5 | 32 | 33))
}

impl SavedBoard {
    /// 冻结单一时刻的设备状态和原始待确认 BB、C0。
    pub(in crate::dc589) fn capture(
        identity: &Identity,
        charging: &Charging,
        health: &Health,
        cards: &Cards,
        settings: &Settings,
        now: Instant,
        wall: OffsetDateTime,
    ) -> Result<Self> {
        let active = charging
            .active
            .iter()
            .map(|(&port, active)| {
                let elapsed = active.elapsed(now);
                SavedCharge {
                    authorization: active.authorization.clone(),
                    quota: active.quota,
                    started_at: active.started_at,
                    elapsed,
                    energy: active.energy_at(charging.effective_power(port), elapsed),
                    peak: active.peak,
                    band: active.band,
                    removed_for: active
                        .detection
                        .removed_since
                        .map(|since| elapsed.saturating_sub(since)),
                    floating_for: active
                        .detection
                        .floating_since
                        .map(|since| elapsed.saturating_sub(since)),
                }
            })
            .collect();
        let mut completed: Vec<_> = charging.completed.iter().copied().collect();
        completed.sort_unstable();
        let pending = charging
            .pending
            .values()
            .chain(charging.pending_start.values())
            .map(|report| &report.frame)
            .chain(
                health
                    .faults
                    .queues
                    .values()
                    .flat_map(|queue| &queue.frames),
            )
            .map(encode)
            .collect::<Result<_, _>>()?;
        Ok(Self {
            version: 1,
            identity: identity.clone(),
            saved_at: wall,
            ports: charging.ports.clone(),
            active,
            completed,
            sensors: health.sensors,
            cards: cards.clone(),
            raw_config: Some(settings.parameters.as_bytes().to_vec()),
            remove_power_deciwatts: settings.remove_power_deciwatts,
            pending,
        })
    }

    /// 验证身份和端口归属，再恢复活动订单、待确认报告和物理状态。
    /// 订单时钟计入停机时长，计量能量从最后的检查点值继续累计。
    pub(in crate::dc589) fn restore(
        self,
        board_id: &str,
        charging: &mut Charging,
        now: Instant,
        wall: OffsetDateTime,
    ) -> Result<(Identity, Health, Cards, Settings)> {
        ensure!(self.version == 1, "不支持的模拟器状态版本 {}", self.version);
        ensure!(self.identity.board_id == board_id, "模拟器状态属于另一块板");
        ensure!(
            self.ports.len() == charging.ports.len(),
            "状态文件端口数量与启动参数不一致"
        );
        ensure!(
            self.remove_power_deciwatts != POWER_CONTROL_FAILURE,
            "状态文件移除功率使用了失败标记"
        );
        let parameters = match &self.raw_config {
            Some(bytes) => Parameters::decode(bytes),
            None => Parameters::from_table(ConfigTable {
                temperature_guard: self.sensors.temperature_guard,
                card_amount_cents: u16::from(self.cards.debit_tenths) * 10,
                ..ConfigTable::default()
            }),
        }
        .context("恢复主板参数失败")?;
        let settings = Settings {
            parameters,
            remove_power_deciwatts: self.remove_power_deciwatts,
        };
        ensure!(
            self.ports
                .iter()
                .all(|port| matches!(port.fault, 0 | 3 | 4)),
            "状态文件端口故障码无效"
        );
        let mut health = Health {
            sensors: self.sensors,
            ..Health::default()
        };
        let mut cards = self.cards;
        settings.apply(&mut health.sensors, &mut cards);
        ensure!(health.sensors.valid(), "状态文件传感器读数或配置无效");
        let downtime = nonnegative_duration(wall - self.saved_at);
        let rules = ChargingRules::from(&settings);
        let mut active = std::collections::BTreeMap::new();
        let mut pending = std::collections::BTreeMap::new();
        let mut pending_start = std::collections::BTreeMap::new();
        let mut completed = std::collections::HashSet::new();
        for (port, order) in self.completed {
            ensure!(
                charging.port_index(port).is_some() && valid_order(&order),
                "已完成订单记录非法"
            );
            completed.insert((port, order));
        }
        for saved in self.active {
            let port = saved.authorization.port;
            ensure!(
                charging.port_index(port).is_some() && saved.authorization.valid(),
                "活动订单授权非法"
            );
            ensure!((1..=5).contains(&saved.band), "活动订单档位非法");
            ensure!(
                saved.authorization.by_energy() == matches!(saved.quota, Quota::EnergyMwh(_)),
                "活动订单额度模式不一致"
            );
            ensure!(
                (2000..=2099).contains(&saved.started_at.year()),
                "活动订单启动日期超出 DC589 范围"
            );
            ensure!(
                !saved.authorization.is_remote()
                    || !completed.contains(&(port, saved.authorization.number)),
                "同一订单同时标记为活动和已完成"
            );
            let elapsed = saved.elapsed.saturating_add(downtime);
            // 已累积的检测时长从恢复点往回定位，停机期间不继续检测。
            let mut detection = Detection {
                removed_since: saved
                    .removed_for
                    .map(|duration| elapsed.saturating_sub(duration.min(saved.elapsed))),
                floating_since: saved
                    .floating_for
                    .map(|duration| elapsed.saturating_sub(duration.min(saved.elapsed))),
            };
            let physical = self.ports[usize::from(port - 1)];
            detection.update(
                elapsed,
                physical.effective_power(),
                physical.connected,
                &rules,
            );
            ensure!(
                active
                    .insert(
                        port,
                        ActiveCharge {
                            authorization: saved.authorization,
                            quota: saved.quota,
                            started_at: saved.started_at,
                            anchor: now,
                            elapsed_at_anchor: elapsed,
                            measured_until: elapsed,
                            energy: saved.energy,
                            peak: saved.peak,
                            band: saved.band,
                            detection,
                        }
                    )
                    .is_none(),
                "同一端口存在多个活动订单"
            );
        }
        for bytes in self.pending {
            let frame = decode(&bytes).context("待确认报文损坏")?;
            if frame.command == LOCAL_START {
                let port = local_start_port(&frame)?;
                ensure!(charging.port_index(port).is_some(), "待确认 B4 端口无效");
                ensure!(
                    pending_start
                        .insert(
                            port,
                            PendingReport {
                                frame,
                                sent_at: None
                            }
                        )
                        .is_none(),
                    "同一端口存在多份待确认 B4"
                );
                continue;
            }
            if frame.command == FAULT {
                let port = fault_port(&frame)?;
                ensure!(
                    port == 0xff || charging.port_index(port).is_some(),
                    "待确认 C0 端口无效"
                );
                health.faults.push(frame)?;
                continue;
            }
            let (port, number) = end_identity(&frame)?;
            if matches!(frame.data[29], 2 | 3) {
                completed.insert((port, number));
            }
            ensure!(
                charging.port_index(port).is_some() && !active.contains_key(&port),
                "待确认报文端口无效或正在充电"
            );
            ensure!(
                pending
                    .insert(
                        port,
                        PendingReport {
                            frame,
                            sent_at: None
                        }
                    )
                    .is_none(),
                "同一端口存在多份待确认 BB"
            );
        }
        charging.ports = self.ports;
        charging.rules = rules;
        charging.active = active;
        charging.completed = completed;
        charging.pending = pending;
        charging.pending_start = pending_start;
        Ok((self.identity, health, cards, settings))
    }

    /// 转换旧 `Snapshot` 中的订单、传感器、端口配置及待确认报告。源文件只读。
    fn import_go(path: &Path) -> Result<Self> {
        let legacy: Legacy =
            serde_json::from_slice(&fs::read(path).context("打开 Go 模拟器状态文件失败")?)
                .context("解析 Go 模拟器状态文件失败")?;
        let cards = Cards {
            statuses: legacy.cards.unwrap_or_default(),
            ..Cards::default()
        };
        let raw_config = match legacy.raw_config.filter(|raw| !raw.is_empty()) {
            Some(raw) => Some(
                STANDARD
                    .decode(raw)
                    .context("Go 原始参数表不是有效的 Base64")?,
            ),
            None => legacy
                .config
                .map(Parameters::from_table)
                .transpose()?
                .map(|value| value.as_bytes().to_vec()),
        };
        let mut ports = Vec::with_capacity(legacy.ports.len());
        for (index, (port, old)) in legacy.ports.into_iter().enumerate() {
            ensure!(
                usize::from(port) == index + 1,
                "Go 状态文件的端口编号不连续"
            );
            ports.push(PortView {
                connected: old.connected,
                power_deciwatts: old.power_deciwatts,
                fault: old.fault,
                present_card: old.present_card,
            });
        }
        let active = legacy
            .charging
            .unwrap_or_default()
            .into_iter()
            .map(|old| old.convert(legacy.saved_at))
            .collect();
        let completed = legacy
            .completed_orders
            .unwrap_or_default()
            .into_iter()
            .filter(|&(_, done)| done)
            .map(|(key, _)| parse_completed(&key))
            .collect::<Result<_>>()?;
        let pending = legacy
            .pending_reports
            .unwrap_or_default()
            .into_iter()
            .map(|saved| {
                let data = STANDARD
                    .decode(saved.data)
                    .context("Go 待确认报文不是有效的 Base64")?;
                let frame = Frame {
                    command: saved.command,
                    session: saved.session,
                    data,
                };
                encode(&frame).context("Go 待确认报告超出报文长度")
            })
            .collect::<Result<_>>()?;
        Ok(Self {
            version: 1,
            identity: legacy.identity,
            saved_at: legacy.saved_at,
            ports,
            active,
            completed,
            sensors: legacy.sensors,
            cards,
            raw_config,
            remove_power_deciwatts: legacy.remove_power_deciwatts,
            pending,
        })
    }
}

/// 读取 Go 快照中本模拟器已支持的配置和运行状态。
#[derive(Deserialize)]
struct Legacy {
    /// Go 写入的板身份。
    identity: Identity,
    /// 旧检查点时刻。
    #[serde(with = "time::serde::rfc3339")]
    saved_at: OffsetDateTime,
    /// Go 快照顶层的温度、烟雾和电压。
    #[serde(flatten)]
    sensors: Sensors,
    /// Go 的配置视图，旧版无原始字节时使用。
    config: Option<ConfigTable>,
    /// 原始五档配置的 Base64 编码，有值时优先于视图。
    raw_config: Option<String>,
    /// Go 保存的 E0 移除功率，单位 0.1 W。
    #[serde(default)]
    remove_power_deciwatts: u16,
    /// Go 最新卡状态缓存，空设备可能写为 null。
    cards: Option<std::collections::BTreeMap<u32, CardStatus>>,
    /// 以十进制端口号为键的物理状态。
    ports: std::collections::BTreeMap<u8, LegacyPort>,
    /// Go 的活动订单列表，空设备可能写为 null。
    charging: Option<Vec<LegacyCharge>>,
    /// 端口号加十六进制 BCD 订单号编码的已完成集合。
    completed_orders: Option<std::collections::BTreeMap<String, bool>>,
    /// 尚未确认的 Go 逻辑帧，空设备可能写为 null。
    pending_reports: Option<Vec<LegacyFrame>>,
}

/// Go 的端口字段。
#[derive(Deserialize)]
struct LegacyPort {
    /// 插接状态。
    connected: bool,
    /// 端口配置功率，单位 0.1 W。
    power_deciwatts: u16,
    /// 尚未处理的故障码。
    #[serde(default)]
    fault: u8,
    /// 当前仍在端口旁的卡号。
    #[serde(default)]
    present_card: u32,
}

/// Go `ChargeState` 中用于续跑的字段及原有单位。
#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct LegacyCharge {
    /// 活动订单所属的端口。
    port: u8,
    /// BCD 订单号。
    order: [u8; 8],
    /// B7 模式。
    mode: u8,
    /// 原始设备起充时间。
    #[serde(with = "time::serde::rfc3339")]
    started: OffsetDateTime,
    /// 已累计的 0.1 W·s。
    energy: u64,
    /// 电量模式下的阈值，单位 mWh。
    target: u32,
    /// 时间模式下的剩余时长，单位 ns，超时后可能为负。
    remaining: i64,
    /// 消费方式原值。
    consumer: u8,
    /// 已使用的卡号。
    card: u32,
    /// 峰值功率，单位 0.1 W。
    peak: u16,
    /// 当前已应用档位，旧设备零值按第一档解释。
    #[serde(default)]
    band: u8,
    /// 连续浮充的整秒数。
    #[serde(default)]
    float_seconds: u32,
    /// 连续移除的整秒数。
    #[serde(default)]
    removed_seconds: u32,
    /// Go 定时充电允许自然结束的最早墙钟时间。
    #[serde(default, with = "time::serde::rfc3339::option")]
    not_before_end: Option<OffsetDateTime>,
}

impl LegacyCharge {
    /// 将 Go 当前额度及累计计量转换为当前状态格式。
    fn convert(self, saved_at: OffsetDateTime) -> SavedCharge {
        let elapsed = nonnegative_duration(saved_at - self.started);
        let authorization = Authorization {
            port: self.port,
            number: self.order,
            mode: self.mode,
            consumer: self.consumer,
            card: self.card,
        };
        let quota = if authorization.by_energy() {
            Quota::EnergyMwh(self.target)
        } else {
            let remaining = Duration::from_nanos(self.remaining.max(0) as u64);
            let earliest = self
                .not_before_end
                .map(|at| nonnegative_duration(at - self.started))
                .unwrap_or_default();
            Quota::Duration(elapsed.saturating_add(remaining).max(earliest))
        };
        SavedCharge {
            authorization,
            quota,
            started_at: self.started,
            elapsed,
            energy: u128::from(self.energy) * NANOS_PER_SECOND,
            peak: self.peak,
            band: self.band.max(1),
            removed_for: (self.removed_seconds > 0)
                .then(|| Duration::from_secs(u64::from(self.removed_seconds))),
            floating_for: (self.float_seconds > 0)
                .then(|| Duration::from_secs(u64::from(self.float_seconds))),
        }
    }
}

/// Go `Frame` 在线路编码前的 JSON 表示。
#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct LegacyFrame {
    /// 协议命令字。
    command: u8,
    /// 原始六字节会话号。
    session: [u8; 6],
    /// Go `[]byte` 编码为 Base64 的报文载荷。
    data: String,
}

/// 查询 BB 的端口与 BCD 订单号，拒绝本阶段尚未迁移的其他待确认帧。
fn end_identity(frame: &Frame) -> Result<(u8, [u8; 8])> {
    ensure!(
        frame.command == 0xbb && frame.session == [0; 6] && frame.data.len() == 44,
        "状态文件包含不支持的待确认报文"
    );
    let port = frame.data[1];
    let number: [u8; 8] = frame.data[2..10].try_into().context("BB 订单号长度错误")?;
    ensure!(port != 0 && valid_order(&number), "BB 端口或订单号无效");
    Ok((port, number))
}

/// 解析 Go 的 `端口:订单BCD十六进制` 键。
fn parse_completed(key: &str) -> Result<(u8, [u8; 8])> {
    let (port, order) = key.split_once(':').context("无效的 Go 已完成订单键")?;
    ensure!(
        order.len() == 16 && order.bytes().all(|value| value.is_ascii_digit()),
        "Go 已完成订单 BCD 格式错误"
    );
    let mut number = [0; 8];
    for (out, pair) in number.iter_mut().zip(order.as_bytes().as_chunks::<2>().0) {
        *out = ((pair[0] - b'0') << 4) | (pair[1] - b'0');
    }
    Ok((port.parse().context("Go 已完成订单的端口号无效")?, number))
}

/// 判断一个设备订单号的每个半字节是否为十进制。
fn valid_order(order: &[u8; 8]) -> bool {
    order.iter().all(|byte| byte >> 4 <= 9 && byte & 0x0f <= 9)
}

/// 系统时钟倒拨时使用零间隔，避免缩短已经发生的时长或反算电量。
fn nonnegative_duration(span: time::Duration) -> Duration {
    Duration::try_from(span).unwrap_or_default()
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::dc589::charging::Scenario;

    // 原样保留 Go Snapshot 的 JSON 字段、Base64 载荷及时间格式。
    const GO_SNAPSHOT: &[u8] = include_bytes!("../../../tests/fixtures/go_dc589_snapshot.json");

    #[tokio::test]
    async fn imports_go_checkpoint_with_no_energy_added_for_downtime() {
        let directory = tempfile::tempdir().unwrap();
        let source = directory.path().join("go.json");
        let target = directory.path().join("rust.json");
        fs::write(&source, GO_SNAPSHOT).unwrap();
        let file = StateFile::open(&target).unwrap();
        let saved = file.load(Some(&source)).unwrap().unwrap();
        let mut charging = Charging::new(2, 1500, Scenario::ByEnergy);
        let wall = saved.saved_at + time::Duration::minutes(1);
        let now = Instant::now();
        let (identity, health, cards, settings) = saved
            .restore("5348240514082652", &mut charging, now, wall)
            .unwrap();
        assert_eq!(identity.software_id, "DC589SW2");
        assert_eq!(identity.software_version, 108);
        assert!(!charging.ports[1].connected);

        let telemetry = charging.telemetry(now).1;
        assert_eq!(
            (
                telemetry[0].charged_seconds,
                telemetry[0].charged_wh,
                telemetry[0].remaining_wh
            ),
            (120, 2, 5)
        );
        assert_eq!(telemetry[0].power_deciwatts, 2500);
        let later = charging.telemetry(now + Duration::from_secs(8)).1;
        assert_eq!(later[0].charged_wh, 3);
        let pending = encode(&charging.pending[&2].frame).unwrap();
        let hex: String = pending.iter().map(|value| format!("{value:02X}")).collect();
        assert_eq!(
            hex,
            "EE34BB000000000000010200000000000000022611282128002611282129000000000001000002000002000000000000000702DC0552"
        );

        file.save(
            SavedBoard::capture(&identity, &charging, &health, &cards, &settings, now, wall)
                .unwrap(),
        )
        .await
        .unwrap();
        assert_eq!(fs::read(&source).unwrap(), GO_SNAPSHOT);
        assert!(
            file.load(Some(&directory.path().join("missing.json")))
                .unwrap()
                .is_some()
        );
    }

    #[test]
    fn imports_go_sensor_state_card_cache_and_pending_faults() {
        let directory = tempfile::tempdir().unwrap();
        let source = directory.path().join("go.json");
        let mut legacy: serde_json::Value = serde_json::from_slice(GO_SNAPSHOT).unwrap();
        legacy["smoke"] = true.into();
        legacy["temperature_c"] = 80.into();
        legacy["voltage_v"] = 231.into();
        legacy["config"]["TemperatureGuard"] = 95.into();
        legacy["ports"]["1"]["fault"] = 3.into();
        legacy["ports"]["1"]["present_card"] = 17564161.into();
        legacy["config"]["CardAmountCents"] = 150.into();
        legacy["cards"] =
            serde_json::json!({"17564161": {"valid": true, "balance_tenths": 88, "denied": true}});
        // C0 使用 Go 快照的逻辑帧格式，与活动订单可以属于同一端口。
        legacy["pending_reports"]
            .as_array_mut()
            .unwrap()
            .push(serde_json::json!({
                "Command": 192,
                "Session": [0, 0, 0, 0, 0, 0],
                "Data": STANDARD.encode([1, 3, 130, 231, 0]),
            }));
        fs::write(&source, serde_json::to_vec(&legacy).unwrap()).unwrap();
        let saved = SavedBoard::import_go(&source).unwrap();
        let now = Instant::now();
        let wall = saved.saved_at;
        let mut charging = Charging::new(2, 1500, Scenario::ByEnergy);
        let (_, health, cards, _) = saved
            .restore("5348240514082652", &mut charging, now, wall)
            .unwrap();
        assert!(health.sensors.smoke);
        assert_eq!(health.sensors.temperature_guard, 95);
        assert_eq!(health.sensors.telemetry().status, 2);
        assert_eq!(charging.ports[0].fault, 3);
        assert_eq!(charging.ports[0].present_card, 17564161);
        assert_eq!(cards.debit_tenths, 15);
        assert_eq!(
            serde_json::to_value(cards.statuses).unwrap(),
            legacy["cards"]
        );
        assert_eq!(charging.telemetry(now).1[0].power_deciwatts, 0);
        let fault = &health.faults.queues[&1].frames[0];
        assert_eq!(
            encode(fault).unwrap(),
            [0xee, 0x0d, 0xc0, 0, 0, 0, 0, 0, 0, 1, 3, 130, 231, 0, 0xaa]
        );
    }

    #[test]
    fn imported_go_raw_parameters_keep_wire_precision_and_removal_power() {
        let directory = tempfile::tempdir().unwrap();
        let source = directory.path().join("go.json");
        let mut legacy: serde_json::Value = serde_json::from_slice(GO_SNAPSHOT).unwrap();
        // Go 可保存小数档位以及 JSON 视图不提供的音量、面板密码。
        let mut bytes = *Parameters::default().as_bytes();
        bytes[1] = 2;
        bytes[8..10].copy_from_slice(&1001_u16.to_le_bytes());
        bytes[30..32].copy_from_slice(&1234_u16.to_le_bytes());
        bytes[32] = 95;
        legacy["raw_config"] = STANDARD.encode(bytes).into();
        legacy["remove_power_deciwatts"] = 125.into();
        fs::write(&source, serde_json::to_vec(&legacy).unwrap()).unwrap();
        let saved = SavedBoard::import_go(&source).unwrap();
        let wall = saved.saved_at;
        let mut charging = Charging::new(2, 1500, Scenario::ByEnergy);
        let (_, health, _, settings) = saved
            .restore("5348240514082652", &mut charging, Instant::now(), wall)
            .unwrap();
        assert_eq!(settings.parameters.as_bytes(), &bytes);
        assert_eq!(settings.remove_power_deciwatts, 125);
        assert_eq!(health.sensors.temperature_guard, 95);
    }

    #[test]
    fn older_rust_checkpoint_uses_saved_guard_and_card_debit() {
        let directory = tempfile::tempdir().unwrap();
        let source = directory.path().join("go.json");
        fs::write(&source, GO_SNAPSHOT).unwrap();
        let mut old = serde_json::to_value(SavedBoard::import_go(&source).unwrap()).unwrap();
        old.as_object_mut().unwrap().remove("raw_config");
        old.as_object_mut()
            .unwrap()
            .remove("remove_power_deciwatts");
        old["sensors"]["temperature_guard"] = 87.into();
        old["cards"]["debit_tenths"] = 23.into();
        let saved: SavedBoard = serde_json::from_value(old).unwrap();
        let wall = saved.saved_at;
        let mut charging = Charging::new(2, 1500, Scenario::ByEnergy);
        let (_, _, _, settings) = saved
            .restore("5348240514082652", &mut charging, Instant::now(), wall)
            .unwrap();
        assert_eq!(settings.parameters.table().temperature_guard, 87);
        assert_eq!(settings.parameters.table().card_amount_cents, 230);
        assert_eq!(settings.remove_power_deciwatts, 0);
    }

    #[test]
    fn restored_order_keeps_band_and_does_not_detect_removal_during_downtime() {
        let directory = tempfile::tempdir().unwrap();
        let source = directory.path().join("go.json");
        fs::write(&source, GO_SNAPSHOT).unwrap();
        let saved = SavedBoard::import_go(&source).unwrap();
        let wall = saved.saved_at;
        let now = Instant::now();
        let mut charging = Charging::new(2, 1500, Scenario::StopOnCommand);
        let (identity, health, cards, mut settings) = saved
            .restore("5348240514082652", &mut charging, now, wall)
            .unwrap();
        settings.parameters = Parameters::from_table(ConfigTable {
            remove_seconds: 5,
            ..settings.parameters.table()
        })
        .unwrap();
        charging.configure(&settings, now).unwrap();
        charging
            .update_port(1, now, |port| port.connected = false)
            .unwrap();
        let saved = SavedBoard::capture(
            &identity,
            &charging,
            &health,
            &cards,
            &settings,
            now + Duration::from_secs(2),
            wall + time::Duration::seconds(2),
        )
        .unwrap();
        let reboot = now + Duration::from_secs(62);
        let mut restored = Charging::new(2, 1500, Scenario::StopOnCommand);
        saved
            .restore(
                "5348240514082652",
                &mut restored,
                reboot,
                wall + time::Duration::seconds(62),
            )
            .unwrap();
        assert_eq!(restored.active[&1].band, 2);
        assert!(restored.update_bands(reboot).unwrap().is_empty());
        assert!(
            !restored
                .complete_due(reboot + Duration::from_secs(2))
                .unwrap()
        );
        assert!(
            restored
                .complete_due(reboot + Duration::from_secs(3))
                .unwrap()
        );
        assert_eq!(&restored.pending[&1].frame.data[40..42], &[1, 2]);
    }

    #[test]
    fn imports_go_local_order_and_unacknowledged_b4() {
        let directory = tempfile::tempdir().unwrap();
        let source = directory.path().join("go.json");
        let mut snapshot: serde_json::Value = serde_json::from_slice(GO_SNAPSHOT).unwrap();
        snapshot["charging"][0]["Consumer"] = 1.into();
        snapshot["charging"][0]["Order"] = serde_json::to_value([0_u8; 8]).unwrap();
        let mut data = [0_u8; 36];
        data[..2].copy_from_slice(&[1, 1]);
        data[23] = 1;
        snapshot["pending_reports"]
            .as_array_mut()
            .unwrap()
            .push(serde_json::json!({
                "Command": LOCAL_START,
                "Session": [0, 0, 0, 0, 0, 0],
                "Data": STANDARD.encode(data),
            }));
        fs::write(&source, serde_json::to_vec(&snapshot).unwrap()).unwrap();
        let saved = SavedBoard::import_go(&source).unwrap();
        let at = saved.saved_at;
        let mut charging = Charging::new(2, 1500, Scenario::StopOnCommand);
        saved
            .restore("5348240514082652", &mut charging, Instant::now(), at)
            .unwrap();
        assert_eq!(charging.active[&1].authorization.consumer, 1);
        assert_eq!(charging.pending_start[&1].frame.data, data);
    }

    #[test]
    fn rejects_overlapping_writes_and_state_from_another_board() {
        let directory = tempfile::tempdir().unwrap();
        let source = directory.path().join("go.json");
        let target = directory.path().join("rust.json");
        fs::write(&source, GO_SNAPSHOT).unwrap();
        let file = StateFile::open(&target).unwrap();
        assert!(StateFile::open(&target).is_err());
        let saved = file.load(Some(&source)).unwrap().unwrap();
        let now = Instant::now();
        let wall = saved.saved_at;
        let mut charging = Charging::new(2, 1500, Scenario::ByEnergy);
        assert!(
            saved
                .restore("5348240514082653", &mut charging, now, wall)
                .is_err()
        );
        assert!(!target.exists());
        assert!(charging.active.is_empty());
        drop(file);
        assert!(StateFile::open(&target).is_ok());
    }
}
