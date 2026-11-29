//! 已打开的文件支持条件请求和字节范围，响应期间不会再次按路径打开。

use std::{collections::VecDeque, io, time::SystemTime};

use axum::{
    body::{Body, Bytes},
    http::{HeaderMap, StatusCode, header},
    response::{IntoResponse, Response},
};
use futures_util::stream;
use tokio::{
    fs::File,
    io::{AsyncReadExt, AsyncSeekExt, SeekFrom},
};
use uuid::Uuid;

use super::artifact::Opened;

#[derive(Clone, Copy)]
struct Span {
    start: u64,
    end: u64,
}

impl Span {
    fn len(self) -> u64 {
        self.end - self.start
    }

    fn label(self, size: u64) -> String {
        format!("bytes {}-{}/{size}", self.start, self.end - 1)
    }
}

enum Segment {
    Text(Bytes),
    File(Span),
}

struct Reader {
    file: File,
    segments: VecDeque<Segment>,
    remaining: u64,
}

pub(super) fn serve(file: Opened, headers: &HeaderMap, head: bool) -> Response {
    let modified = file.modified.and_then(to_seconds);
    let mut response = Response::builder()
        .header(header::CONTENT_TYPE, file.mime)
        .header(
            header::CONTENT_DISPOSITION,
            format!("attachment; filename=\"{}\"", file.name),
        );
    if let Some(at) = file.modified.filter(|_| modified.is_some()) {
        response = response.header(header::LAST_MODIFIED, httpdate::fmt_http_date(at));
    }
    if let Some(status) = precondition(headers, modified) {
        return response
            .status(status)
            .body(Body::empty())
            .expect("导出响应头有效");
    }
    let spans = if can_range(headers, modified) {
        match header_value(headers, header::RANGE).map(|value| parse_ranges(value, file.size)) {
            Some(Ok(spans)) => spans,
            Some(Err(reason)) => return invalid_range(reason, file.size),
            None => Vec::new(),
        }
    } else {
        Vec::new()
    };
    let mut segments = VecDeque::new();
    let (status, length) = match spans.as_slice() {
        [span] => {
            response = response.header(header::CONTENT_RANGE, span.label(file.size));
            segments.push_back(Segment::File(*span));
            (StatusCode::PARTIAL_CONTENT, span.len())
        }
        [] => {
            if file.size > 0 {
                segments.push_back(Segment::File(Span {
                    start: 0,
                    end: file.size,
                }));
            }
            (StatusCode::OK, file.size)
        }
        ranges => {
            let boundary = Uuid::new_v4().simple().to_string();
            let mut length = 0u64;
            for span in ranges {
                let text = format!(
                    "--{boundary}\r\nContent-Range: {}\r\nContent-Type: {}\r\n\r\n",
                    span.label(file.size),
                    file.mime
                );
                length = length.saturating_add(text.len() as u64 + span.len() + 2);
                segments.push_back(Segment::Text(Bytes::from(text)));
                segments.push_back(Segment::File(*span));
                segments.push_back(Segment::Text(Bytes::from_static(b"\r\n")));
            }
            let last = format!("--{boundary}--\r\n");
            length = length.saturating_add(last.len() as u64);
            segments.push_back(Segment::Text(Bytes::from(last)));
            response.headers_mut().expect("导出响应头有效").insert(
                header::CONTENT_TYPE,
                format!("multipart/byteranges; boundary={boundary}")
                    .parse()
                    .expect("边界标识是 ASCII"),
            );
            (StatusCode::PARTIAL_CONTENT, length)
        }
    };
    let body = if head {
        Body::empty()
    } else {
        let reader = Reader {
            file: File::from_std(file.file),
            segments,
            remaining: 0,
        };
        Body::from_stream(stream::try_unfold(reader, next))
    };
    response
        .status(status)
        .header(header::CONTENT_LENGTH, length.to_string())
        .header(header::ACCEPT_RANGES, "bytes")
        .body(body)
        .expect("导出响应头有效")
}

async fn next(mut reader: Reader) -> io::Result<Option<(Bytes, Reader)>> {
    if reader.remaining == 0 {
        match reader.segments.pop_front() {
            Some(Segment::Text(text)) => return Ok(Some((text, reader))),
            Some(Segment::File(span)) => {
                reader.file.seek(SeekFrom::Start(span.start)).await?;
                reader.remaining = span.len();
            }
            None => return Ok(None),
        }
    }
    let chunk = reader.remaining.min(64 << 10) as usize;
    let mut data = vec![0; chunk];
    let size = reader.file.read(&mut data).await?;
    if size == 0 {
        return Err(io::Error::new(
            io::ErrorKind::UnexpectedEof,
            "导出文件提前结束",
        ));
    }
    reader.remaining -= size as u64;
    data.truncate(size);
    Ok(Some((Bytes::from(data), reader)))
}

fn header_value(headers: &HeaderMap, key: header::HeaderName) -> Option<&str> {
    headers
        .get(key)
        .and_then(|value| value.to_str().ok())
        .filter(|value| !value.is_empty())
}

fn to_seconds(at: SystemTime) -> Option<u64> {
    at.duration_since(SystemTime::UNIX_EPOCH)
        .ok()
        .map(|elapsed| elapsed.as_secs())
        .filter(|seconds| *seconds > 0)
}

fn time_header(headers: &HeaderMap, key: header::HeaderName) -> Option<u64> {
    to_seconds(httpdate::parse_http_date(header_value(headers, key)?).ok()?)
}

fn precondition(headers: &HeaderMap, modified: Option<u64>) -> Option<StatusCode> {
    let expected = header_value(headers, header::IF_MATCH);
    if expected.is_some_and(|etag| !etag.split(',').any(|entry| entry.trim() == "*"))
        || expected.is_none()
            && modified
                .zip(time_header(headers, header::IF_UNMODIFIED_SINCE))
                .is_some_and(|(actual, since)| actual > since)
    {
        return Some(StatusCode::PRECONDITION_FAILED);
    }
    let none_match = header_value(headers, header::IF_NONE_MATCH);
    if none_match.is_some_and(|etag| etag.split(',').any(|entry| entry.trim() == "*"))
        || none_match.is_none()
            && modified
                .zip(time_header(headers, header::IF_MODIFIED_SINCE))
                .is_some_and(|(actual, since)| actual <= since)
    {
        return Some(StatusCode::NOT_MODIFIED);
    }
    None
}

fn can_range(headers: &HeaderMap, modified: Option<u64>) -> bool {
    header_value(headers, header::IF_RANGE).is_none()
        || modified.is_some_and(|actual| time_header(headers, header::IF_RANGE) == Some(actual))
}

enum RangeError {
    Syntax,
    NoOverlap,
}

fn parse_ranges(value: &str, size: u64) -> Result<Vec<Span>, RangeError> {
    let ranges = value.strip_prefix("bytes=").ok_or(RangeError::Syntax)?;
    let mut spans = Vec::new();
    let mut no_overlap = false;
    for range in ranges
        .split(',')
        .map(str::trim)
        .filter(|range| !range.is_empty())
    {
        let (start, end) = range.split_once('-').ok_or(RangeError::Syntax)?;
        let start = start.trim();
        let end = end.trim();
        let span = if start.is_empty() {
            let suffix = end.parse::<u64>().map_err(|_| RangeError::Syntax)?;
            if suffix == 0 || size == 0 {
                no_overlap = true;
                continue;
            }
            Span {
                start: size.saturating_sub(suffix),
                end: size,
            }
        } else {
            let start = start.parse::<u64>().map_err(|_| RangeError::Syntax)?;
            if start >= size {
                no_overlap = true;
                continue;
            }
            let end = if end.is_empty() {
                size - 1
            } else {
                end.parse::<u64>().map_err(|_| RangeError::Syntax)?
            };
            if end < start {
                return Err(RangeError::Syntax);
            }
            Span {
                start,
                end: end.min(size - 1) + 1,
            }
        };
        spans.push(span);
    }
    if no_overlap && spans.is_empty() && size > 0 {
        return Err(RangeError::NoOverlap);
    }
    if spans
        .iter()
        .map(|span| span.len())
        .try_fold(0, u64::checked_add)
        .is_none_or(|sum| sum > size)
    {
        return Ok(Vec::new());
    }
    Ok(spans)
}

fn invalid_range(reason: RangeError, size: u64) -> Response {
    let message = match reason {
        RangeError::Syntax => "invalid range\n",
        RangeError::NoOverlap => "invalid range: failed to overlap\n",
    };
    let mut response = (StatusCode::RANGE_NOT_SATISFIABLE, message).into_response();
    if matches!(reason, RangeError::NoOverlap) {
        response.headers_mut().insert(
            header::CONTENT_RANGE,
            format!("bytes */{size}").parse().expect("文件长度是数字"),
        );
    }
    response
}
