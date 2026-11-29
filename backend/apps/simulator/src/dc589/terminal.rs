use std::io::{self, IsTerminal};

use anyhow::{Context, Result, ensure};
use crossterm::{
    event::{
        DisableBracketedPaste, EnableBracketedPaste, Event as TerminalEvent, EventStream, KeyCode,
        KeyEvent, KeyEventKind, KeyModifiers,
    },
    execute,
};
use futures_util::StreamExt;
use ratatui::{
    Frame,
    layout::{Constraint, Layout, Rect},
    style::{Color, Modifier, Style},
    text::Line,
    widgets::{Block, List, ListState, Paragraph, Row, Table, Tabs, Wrap},
};
use tokio::{
    sync::mpsc,
    time::{Duration, MissedTickBehavior, interval},
};

use super::control::{self, Event, Request, Snapshot};

/// 标签和事件模板复用本地控制接口。配置模板由当前参数填充。
const ACTIONS: &[(&str, &str)] = &[
    (
        "调整功率",
        r#"{"type":"power","port":1,"power_deciwatts":1500}"#,
    ),
    ("插入", r#"{"type":"plug","port":1}"#),
    ("拔出", r#"{"type":"unplug","port":1}"#),
    ("刷卡", r#"{"type":"card","port":1,"card":1}"#),
    ("移卡", r#"{"type":"remove-card","port":1}"#),
    ("查询余额", r#"{"type":"balance","card":1}"#),
    (
        "本地启动",
        r#"{"type":"local-start","port":1,"consumer":0,"quantity":0,"card":0}"#,
    ),
    ("设置端口故障", r#"{"type":"fault","port":1,"code":3}"#),
    ("调整温度", r#"{"type":"temperature","temperature_c":25}"#),
    ("调整电压", r#"{"type":"voltage","voltage_v":220}"#),
    ("设置烟感", r#"{"type":"smoke","code":1}"#),
    ("编辑参数表", ""),
    ("请求参数同步", r#"{"type":"request-config"}"#),
    ("发送心跳", r#"{"type":"heartbeat"}"#),
    ("请求校时", r#"{"type":"request-time"}"#),
    ("断线重连", r#"{"type":"disconnect"}"#),
    ("复位设备", r#"{"type":"restart"}"#),
];

/// 事件编辑区。光标按字符定位，粘贴中文时不会截断 UTF-8。
struct Editor {
    chars: Vec<char>,
    cursor: usize,
}

impl Editor {
    fn new(text: &str) -> Self {
        let chars: Vec<_> = text.chars().collect();
        let cursor = chars.len();
        Self { chars, cursor }
    }

    /// 插入文本并限制长度，与 HTTP 控制体的 4096 字节上限一致。
    fn insert(&mut self, text: &str) {
        let used = self.chars.iter().map(|c| c.len_utf8()).sum::<usize>();
        if used + text.len() <= 4096 {
            self.chars.splice(self.cursor..self.cursor, text.chars());
            self.cursor += text.chars().count();
        }
    }

    fn key(&mut self, key: KeyEvent) {
        match key.code {
            KeyCode::Char('u') if key.modifiers.contains(KeyModifiers::CONTROL) => {
                self.chars.clear();
                self.cursor = 0;
            }
            KeyCode::Char(ch) if !key.modifiers.contains(KeyModifiers::CONTROL) => {
                self.insert(ch.encode_utf8(&mut [0; 4]));
            }
            KeyCode::Backspace if self.cursor > 0 => {
                self.cursor -= 1;
                self.chars.remove(self.cursor);
            }
            KeyCode::Delete if self.cursor < self.chars.len() => {
                self.chars.remove(self.cursor);
            }
            KeyCode::Left => self.cursor = self.cursor.saturating_sub(1),
            KeyCode::Right => self.cursor = (self.cursor + 1).min(self.chars.len()),
            KeyCode::Home => self.cursor = 0,
            KeyCode::End => self.cursor = self.chars.len(),
            _ => {}
        }
    }
}

/// 终端视图只保留最新设备快照，所有操作由设备循环串行处理。
#[derive(Default)]
struct View {
    snapshot: Option<Snapshot>,
    page: usize,
    scroll: u16,
    menu: Option<ListState>,
    editor: Option<Editor>,
    notice: String,
}

impl View {
    async fn apply(&mut self, input: &mpsc::Sender<Request>, event: Event, refresh: bool) {
        match control::execute(input, event).await {
            Some(Ok(snapshot)) => {
                self.snapshot = Some(snapshot);
                if !refresh {
                    self.notice = "操作已提交".to_owned();
                }
            }
            Some(Err(error)) => self.notice = error,
            None => {
                self.snapshot = None;
                self.notice = "等待设备状态".to_owned();
            }
        }
    }

    /// 处理快捷键，返回退出标记。输入无效时保留草稿。
    async fn key(&mut self, input: &mpsc::Sender<Request>, key: KeyEvent) -> Result<bool> {
        if key.kind == KeyEventKind::Release {
            return Ok(false);
        }
        if key.code == KeyCode::Char('c') && key.modifiers.contains(KeyModifiers::CONTROL) {
            return Ok(true);
        }
        if let Some(editor) = &mut self.editor {
            match key.code {
                KeyCode::Esc => self.editor = None,
                KeyCode::Enter => {
                    let text: String = editor.chars.iter().collect();
                    match serde_json::from_str(&text) {
                        Ok(event) => {
                            self.editor = None;
                            self.apply(input, event, false).await;
                        }
                        Err(error) => self.notice = format!("事件格式错误 · {error}"),
                    }
                }
                _ => editor.key(key),
            }
        } else if let Some(menu) = &mut self.menu {
            let index = menu.selected().unwrap_or(0);
            match key.code {
                KeyCode::Char('q') => return Ok(true),
                KeyCode::Esc => self.menu = None,
                KeyCode::Up => menu.select(Some(index.saturating_sub(1))),
                KeyCode::Down => menu.select(Some((index + 1).min(ACTIONS.len() - 1))),
                KeyCode::Enter => {
                    let (_, template) = ACTIONS[index];
                    let text = if template.is_empty() {
                        let Some(snapshot) = &self.snapshot else {
                            self.notice = "等待读取参数表".to_owned();
                            return Ok(false);
                        };
                        serde_json::to_string(
                            &serde_json::json!({"type": "config", "config": snapshot.config}),
                        )?
                    } else {
                        template.to_owned()
                    };
                    self.menu = None;
                    self.editor = Some(Editor::new(&text));
                }
                _ => {}
            }
        } else {
            match key.code {
                KeyCode::Char('q') => return Ok(true),
                KeyCode::Char('m') => self.menu = Some(ListState::default().with_selected(Some(0))),
                KeyCode::Tab => {
                    self.page = (self.page + 1) % 5;
                    self.scroll = 0;
                }
                KeyCode::Down => self.scroll = self.scroll.saturating_add(1).min(200),
                KeyCode::Up => self.scroll = self.scroll.saturating_sub(1),
                _ => {}
            }
        }
        Ok(false)
    }

    fn draw(&mut self, frame: &mut Frame) {
        let [header, content, notice, help] = Layout::vertical([
            Constraint::Length(2),
            Constraint::Min(0),
            Constraint::Length(1),
            Constraint::Length(1),
        ])
        .areas(frame.area());
        let online = self.snapshot.as_ref().is_some_and(|state| state.online);
        let title = if online {
            "DC589 在线"
        } else {
            "DC589 离线"
        };
        frame.render_widget(
            Tabs::new(["端口", "卡片", "参数", "待确认", "日志"])
                .select(self.page)
                .highlight_style(Style::new().fg(Color::Cyan).add_modifier(Modifier::BOLD))
                .block(Block::new().title(title)),
            header,
        );
        let help_text = if let Some(editor) = &self.editor {
            let mut text: String = editor.chars[..editor.cursor].iter().collect();
            text.push('│');
            text.extend(editor.chars[editor.cursor..].iter());
            frame.render_widget(
                Paragraph::new(text)
                    .wrap(Wrap { trim: false })
                    .block(Block::bordered().title("事件参数")),
                content,
            );
            "Enter 提交  Esc 返回  Ctrl+U 清空"
        } else if let Some(menu) = &mut self.menu {
            let list = List::new(ACTIONS.iter().map(|(label, _)| *label))
                .highlight_symbol("› ")
                .highlight_style(Style::new().fg(Color::Cyan).add_modifier(Modifier::BOLD))
                .block(Block::bordered().title("设备操作"));
            frame.render_stateful_widget(list, content, menu);
            "↑/↓ 选择  Enter 编辑  Esc 返回  q 退出"
        } else {
            self.draw_state(frame, content);
            "Tab 切页  ↑/↓ 滚动  m 操作  q 退出"
        };
        frame.render_widget(Line::raw(&self.notice), notice);
        frame.render_widget(Line::raw(help_text), help);
    }

    fn draw_state(&self, frame: &mut Frame, area: Rect) {
        let Some(snapshot) = &self.snapshot else {
            frame.render_widget(Paragraph::new("等待设备状态"), area);
            return;
        };
        match self.page {
            0 => {
                let rows = snapshot.ports.iter().map(|(port, physical)| {
                    let active = snapshot.charging.iter().find(|charge| &charge.port == port);
                    let state = if physical.fault != 0 {
                        format!("故障 {}", physical.fault)
                    } else if active.is_some() {
                        "充电".to_owned()
                    } else {
                        "空闲".to_owned()
                    };
                    Row::new([
                        port.to_string(),
                        state,
                        if physical.connected {
                            "已插入".to_owned()
                        } else {
                            "已拔出".to_owned()
                        },
                        format!(
                            "{:.1}",
                            f64::from(active.map_or(0, |_| physical.effective_power())) / 10.0
                        ),
                        if physical.present_card == 0 {
                            "—".to_owned()
                        } else {
                            physical.present_card.to_string()
                        },
                    ])
                });
                let title = format!(
                    "{} °C  {} V  心跳 {} 秒",
                    snapshot.sensors.temperature_c,
                    snapshot.sensors.voltage_v,
                    snapshot.heartbeat_seconds
                );
                frame.render_widget(
                    Table::new(rows, [6, 10, 10, 12, 18].map(Constraint::Length))
                        .header(Row::new(["端口", "状态", "插接", "功率 W", "当前卡号"]))
                        .block(Block::bordered().title(title)),
                    area,
                );
            }
            1 => {
                let rows = snapshot.cards.iter().map(|(number, card)| {
                    Row::new([
                        number.to_string(),
                        if card.valid {
                            "有效".to_owned()
                        } else {
                            "无效".to_owned()
                        },
                        format!("{:.1}", f64::from(card.balance_tenths) / 10.0),
                        if card.denied {
                            "拒绝".to_owned()
                        } else {
                            "—".to_owned()
                        },
                    ])
                });
                frame.render_widget(
                    Table::new(rows, [16, 12, 12, 12].map(Constraint::Length))
                        .header(Row::new(["卡号", "状态", "余额 元", "刷卡"]))
                        .block(Block::bordered().title("平台应答")),
                    area,
                );
            }
            2 => {
                let config = serde_json::to_string_pretty(&snapshot.config).unwrap_or_default();
                frame.render_widget(
                    Paragraph::new(config)
                        .scroll((self.scroll, 0))
                        .wrap(Wrap { trim: false })
                        .block(Block::bordered().title(format!(
                            "{} · 移除检测功率 {:.1} W",
                            snapshot.terminal.board_id,
                            f64::from(snapshot.remove_power_deciwatts) / 10.0
                        ))),
                    area,
                );
            }
            3 => {
                let status = &snapshot.terminal;
                frame.render_widget(
                    Paragraph::new(format!(
                        "本地启动 B4  {}\n充电结束 BB  {}\n设备故障 C0  {}",
                        status.starts, status.ends, status.faults
                    ))
                    .block(Block::bordered().title("待确认报告")),
                    area,
                );
            }
            _ => {
                let log: Vec<_> = snapshot.terminal.log.iter().rev().map(Line::raw).collect();
                frame.render_widget(
                    Paragraph::new(log)
                        .scroll((self.scroll, 0))
                        .wrap(Wrap { trim: false })
                        .block(Block::bordered().title("最近会话事件")),
                    area,
                );
            }
        }
    }
}

/// 终端退出、错误或外部信号取消时恢复外屏及输入模式。
struct TerminalGuard;

impl Drop for TerminalGuard {
    fn drop(&mut self) {
        let _ = execute!(io::stdout(), DisableBracketedPaste);
        let _ = ratatui::try_restore();
    }
}

/// 在环回 HTTP 旁运行终端界面，状态查询和操作共用设备队列。
pub(super) async fn run(input: mpsc::Sender<Request>) -> Result<()> {
    ensure!(
        io::stdin().is_terminal() && io::stdout().is_terminal(),
        "--tui 需要交互终端"
    );
    let _guard = TerminalGuard;
    let mut terminal = ratatui::try_init().context("初始化终端失败")?;
    execute!(io::stdout(), EnableBracketedPaste)?;
    let mut events = EventStream::new();
    let mut refresh = interval(Duration::from_millis(750));
    refresh.set_missed_tick_behavior(MissedTickBehavior::Skip);
    let mut view = View::default();
    loop {
        terminal.draw(|frame| view.draw(frame))?;
        tokio::select! {
            _ = refresh.tick() => view.apply(&input, Event::State, true).await,
            event = events.next() => match event {
                Some(Ok(TerminalEvent::Key(key))) => {
                    if view.key(&input, key).await? { return Ok(()); }
                }
                Some(Ok(TerminalEvent::Paste(text))) => {
                    if let Some(editor) = &mut view.editor { editor.insert(&text); }
                }
                Some(Ok(_)) => {}
                Some(Err(error)) => return Err(error).context("读取终端输入失败"),
                None => return Ok(()),
            }
        }
    }
}
