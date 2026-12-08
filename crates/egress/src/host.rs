// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

use std::net::{IpAddr, Ipv4Addr, Ipv6Addr};

use crate::policy::{Denied, Reason};

/// Reads a URL or dial host. `Ok(Some(ip))` for an IP literal, including the
/// legacy spellings libc's `inet_aton` accepts ("2130706433", "0x7f.1",
/// "017700000001" are all 127.0.0.1), so such a host is checked as the
/// address a client would really reach and never sent to DNS. `Ok(None)`
/// for a host name. A host that looks numeric but is not a valid address,
/// or an IPv6 literal with a zone, is refused.
pub fn parse_host(host: &str) -> Result<Option<IpAddr>, Denied> {
    let trimmed = host.trim();
    let h = trimmed.strip_suffix('.').unwrap_or(trimmed);
    let h = h
        .strip_prefix('[')
        .and_then(|x| x.strip_suffix(']'))
        .unwrap_or(h);
    let invalid = || Denied::new(host, Reason::InvalidHost);
    if h.is_empty() {
        return Err(invalid());
    }
    if h.contains(':') || h.contains('%') {
        return h
            .parse::<Ipv6Addr>()
            .map(|a| Some(IpAddr::V6(a)))
            .map_err(|_| invalid());
    }
    let parts: Vec<&str> = h.split('.').collect();
    if !parts.iter().all(|p| is_numeric_part(p)) {
        return Ok(None);
    }
    parse_legacy_ipv4(&parts)
        .map(|a| Some(IpAddr::V4(a)))
        .ok_or_else(invalid)
}

fn is_numeric_part(p: &str) -> bool {
    if p.is_empty() {
        return false;
    }
    let lower = p.to_ascii_lowercase();
    match lower.strip_prefix("0x") {
        Some(rest) => rest.chars().all(|c| c.is_ascii_hexdigit()),
        None => p.chars().all(|c| c.is_ascii_digit()),
    }
}

/// inet_aton: one to four parts, each decimal, octal (leading 0) or hex
/// (0x); the last part fills the remaining bytes.
fn parse_legacy_ipv4(parts: &[&str]) -> Option<Ipv4Addr> {
    if parts.is_empty() || parts.len() > 4 {
        return None;
    }
    let mut vals = Vec::with_capacity(parts.len());
    for p in parts {
        let lower = p.to_ascii_lowercase();
        let v = if let Some(hex) = lower.strip_prefix("0x") {
            if hex.is_empty() {
                0
            } else {
                u32::from_str_radix(hex, 16).ok()?
            }
        } else if p.len() > 1 && p.starts_with('0') {
            u32::from_str_radix(&p[1..], 8).ok()?
        } else {
            p.parse::<u32>().ok()?
        };
        vals.push(v);
    }
    let (last, head) = vals.split_last()?;
    let mut n: u32 = 0;
    for (i, v) in head.iter().enumerate() {
        let byte = u8::try_from(*v).ok()?;
        n |= u32::from(byte) << (24 - 8 * i);
    }
    let last_bits = 8 * (5 - vals.len());
    if last_bits < 32 && u64::from(*last) >= 1u64 << last_bits {
        return None;
    }
    Some(Ipv4Addr::from_bits(n | last))
}
