// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

use std::fmt;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr};
use std::str::FromStr;
use std::sync::Arc;

/// Why an address or URL was refused. The strings are shared with
/// `internal/egress` and the case table: do not rename them.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum Reason {
    Metadata,
    Cluster,
    DeniedCidr,
    Unspecified,
    Loopback,
    Private,
    Cgnat,
    LinkLocal,
    UniqueLocal,
    Multicast,
    Broadcast,
    Documentation,
    Benchmarking,
    Reserved,
    InvalidHost,
    Scheme,
    RedirectLimit,
    NoAddresses,
}

impl Reason {
    pub fn as_str(self) -> &'static str {
        match self {
            Reason::Metadata => "metadata",
            Reason::Cluster => "cluster",
            Reason::DeniedCidr => "denied_cidr",
            Reason::Unspecified => "unspecified",
            Reason::Loopback => "loopback",
            Reason::Private => "private",
            Reason::Cgnat => "cgnat",
            Reason::LinkLocal => "link_local",
            Reason::UniqueLocal => "unique_local",
            Reason::Multicast => "multicast",
            Reason::Broadcast => "broadcast",
            Reason::Documentation => "documentation",
            Reason::Benchmarking => "benchmarking",
            Reason::Reserved => "reserved",
            Reason::InvalidHost => "invalid_host",
            Reason::Scheme => "scheme",
            Reason::RedirectLimit => "redirect_limit",
            Reason::NoAddresses => "no_addresses",
        }
    }
}

impl fmt::Display for Reason {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

/// A refusal.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Denied {
    /// The host as given; may be empty.
    pub host: String,
    /// The refused address, when the refusal is about one.
    pub addr: Option<IpAddr>,
    pub reason: Reason,
}

impl Denied {
    pub(crate) fn new(host: &str, reason: Reason) -> Self {
        Denied {
            host: host.to_owned(),
            addr: None,
            reason,
        }
    }
}

impl fmt::Display for Denied {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match (&self.addr, self.host.is_empty()) {
            (Some(a), false) => write!(
                f,
                "egress: {} resolves to {a}, refused ({})",
                self.host, self.reason
            ),
            (Some(a), true) => write!(f, "egress: address {a} refused ({})", self.reason),
            (None, _) => write!(f, "egress: {:?} refused ({})", self.host, self.reason),
        }
    }
}

impl std::error::Error for Denied {}

/// An IP prefix such as `10.96.0.0/12` or `fd00::/8`.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Cidr {
    addr: IpAddr,
    len: u8,
}

impl Cidr {
    pub fn new(addr: IpAddr, len: u8) -> Option<Self> {
        let max = if addr.is_ipv4() { 32 } else { 128 };
        (len <= max).then_some(Cidr { addr, len })
    }

    pub fn contains(&self, ip: IpAddr) -> bool {
        match (self.addr, ip) {
            (IpAddr::V4(n), IpAddr::V4(i)) => prefix_eq(
                u128::from(n.to_bits()),
                u128::from(i.to_bits()),
                32,
                self.len,
            ),
            (IpAddr::V6(n), IpAddr::V6(i)) => prefix_eq(n.to_bits(), i.to_bits(), 128, self.len),
            _ => false,
        }
    }
}

fn prefix_eq(a: u128, b: u128, width: u32, len: u8) -> bool {
    let len = u32::from(len);
    if len == 0 {
        return true;
    }
    let shift = width - len;
    (a >> shift) == (b >> shift)
}

impl FromStr for Cidr {
    type Err = String;
    fn from_str(s: &str) -> Result<Self, String> {
        let (a, l) = s
            .split_once('/')
            .ok_or_else(|| format!("{s:?}: not a CIDR"))?;
        let addr: IpAddr = a.parse().map_err(|e| format!("{s:?}: {e}"))?;
        let len: u8 = l.parse().map_err(|e| format!("{s:?}: {e}"))?;
        Cidr::new(addr, len).ok_or_else(|| format!("{s:?}: prefix too long"))
    }
}

fn cidr(s: &str) -> Cidr {
    s.parse().expect("built-in CIDR")
}

type AllowFn = Arc<dyn Fn(&str) -> bool + Send + Sync>;

/// What may be called. The default refuses every special range and allows
/// every public address.
#[derive(Clone, Default)]
pub struct Policy {
    /// The cluster's pod and service ranges, refused even when public.
    pub cluster_cidrs: Vec<Cidr>,
    /// Further ranges an admin refuses.
    pub deny_cidrs: Vec<Cidr>,
    /// Host names (or IP literals) that skip the range checks: an admin's
    /// named internal hosts and a team's own project Services. Case and a
    /// trailing dot are ignored; `*.example.internal` matches any name below
    /// example.internal.
    pub allow_hosts: Vec<String>,
    /// Asked as well, when set: the hook for the same-team Service exception
    /// when the list of Services is not static.
    pub allow_host: Option<AllowFn>,
}

impl fmt::Debug for Policy {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Policy")
            .field("cluster_cidrs", &self.cluster_cidrs)
            .field("deny_cidrs", &self.deny_cidrs)
            .field("allow_hosts", &self.allow_hosts)
            .field("allow_host", &self.allow_host.is_some())
            .finish()
    }
}

pub(crate) fn normalize_host(h: &str) -> String {
    let h = h.trim().to_ascii_lowercase();
    let h = h.strip_suffix('.').unwrap_or(&h);
    let h = h.strip_prefix('[').unwrap_or(h);
    h.strip_suffix(']').unwrap_or(h).to_owned()
}

impl Policy {
    /// Whether `host` is on the allowlist.
    pub fn host_allowed(&self, host: &str) -> bool {
        let h = normalize_host(host);
        if h.is_empty() {
            return false;
        }
        let listed = self.allow_hosts.iter().any(|a| {
            let a = normalize_host(a);
            match a.strip_prefix("*.") {
                Some(suffix) => h.ends_with(&format!(".{suffix}")),
                None => a == h,
            }
        });
        listed || self.allow_host.as_ref().is_some_and(|f| f(&h))
    }

    /// Checks an address for a host that is not on the allowlist.
    pub fn check_ip(&self, addr: IpAddr) -> Result<(), Denied> {
        self.check(addr, false)
    }

    pub(crate) fn check(&self, addr: IpAddr, allowed: bool) -> Result<(), Denied> {
        let ip = unwrap(addr);
        let deny = |reason| {
            Err(Denied {
                host: String::new(),
                addr: Some(addr),
                reason,
            })
        };
        if is_metadata(ip) {
            return deny(Reason::Metadata);
        }
        if allowed {
            return Ok(());
        }
        if self
            .cluster_cidrs
            .iter()
            .any(|c| c.contains(ip) || c.contains(addr))
        {
            return deny(Reason::Cluster);
        }
        if self
            .deny_cidrs
            .iter()
            .any(|c| c.contains(ip) || c.contains(addr))
        {
            return deny(Reason::DeniedCidr);
        }
        match classify(ip) {
            Some(r) => deny(r),
            None => Ok(()),
        }
    }
}

/// The IPv4 address inside an IPv4-mapped (`::ffff:a.b.c.d`),
/// IPv4-compatible (`::a.b.c.d`), NAT64 (`64:ff9b::/96`) or 6to4
/// (`2002::/16`) IPv6 address, else `addr` itself.
pub fn unwrap(addr: IpAddr) -> IpAddr {
    let IpAddr::V6(v6) = addr else { return addr };
    if let Some(v4) = v6.to_ipv4_mapped() {
        return IpAddr::V4(v4);
    }
    let o = v6.octets();
    let tail = Ipv4Addr::new(o[12], o[13], o[14], o[15]);
    if cidr("64:ff9b::/96").contains(addr)
        || (cidr("::/96").contains(addr)
            && v6 != Ipv6Addr::UNSPECIFIED
            && v6 != Ipv6Addr::LOCALHOST)
    {
        return IpAddr::V4(tail);
    }
    if cidr("2002::/16").contains(addr) {
        return IpAddr::V4(Ipv4Addr::new(o[2], o[3], o[4], o[5]));
    }
    addr
}

const METADATA: [&str; 5] = [
    "169.254.169.254", // AWS, GCP, Azure, OpenStack, DigitalOcean
    "169.254.169.253", // AWS DNS
    "169.254.170.2",   // AWS ECS task metadata
    "100.100.100.200", // Alibaba Cloud
    "fd00:ec2::254",   // AWS IPv6
];

fn is_metadata(ip: IpAddr) -> bool {
    METADATA
        .iter()
        .any(|m| m.parse::<IpAddr>().is_ok_and(|m| m == ip))
}

// The IANA special-purpose registries, most specific first; the same order
// as internal/egress.
const V4_RULES: &[(&str, Reason)] = &[
    ("255.255.255.255/32", Reason::Broadcast),
    ("0.0.0.0/8", Reason::Unspecified),
    ("10.0.0.0/8", Reason::Private),
    ("100.64.0.0/10", Reason::Cgnat),
    ("127.0.0.0/8", Reason::Loopback),
    ("169.254.0.0/16", Reason::LinkLocal),
    ("172.16.0.0/12", Reason::Private),
    ("192.0.0.0/24", Reason::Reserved),
    ("192.0.2.0/24", Reason::Documentation),
    ("192.88.99.0/24", Reason::Reserved),
    ("192.168.0.0/16", Reason::Private),
    ("198.18.0.0/15", Reason::Benchmarking),
    ("198.51.100.0/24", Reason::Documentation),
    ("203.0.113.0/24", Reason::Documentation),
    ("224.0.0.0/4", Reason::Multicast),
    ("240.0.0.0/4", Reason::Reserved),
];

const V6_RULES: &[(&str, Reason)] = &[
    ("::/128", Reason::Unspecified),
    ("::1/128", Reason::Loopback),
    ("2001:db8::/32", Reason::Documentation),
    ("3fff::/20", Reason::Documentation),
    ("2001::/23", Reason::Reserved),
    ("fc00::/7", Reason::UniqueLocal),
    ("fe80::/10", Reason::LinkLocal),
    ("ff00::/8", Reason::Multicast),
];

fn classify(ip: IpAddr) -> Option<Reason> {
    let rules = if ip.is_ipv4() { V4_RULES } else { V6_RULES };
    if let Some((_, r)) = rules.iter().find(|(c, _)| cidr(c).contains(ip)) {
        return Some(*r);
    }
    (ip.is_ipv6() && !cidr("2000::/3").contains(ip)).then_some(Reason::Reserved)
}
