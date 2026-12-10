// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Geo headers (WP-16): the client's country, looked up in an optional
//! MaxMind-format database (GeoLite2 Country, DB-IP Lite Country, ...) named
//! by `PLOYD_EDGE_GEOIP_DB`, is put on the requests ployd-edge forwards as
//! `x-ployd-ip-country` (ISO 3166-1 alpha-2), which `@ployd/functions`'
//! `geolocation()` reads. Country only. Without a database (unset, missing
//! or unreadable) no geo header is sent at all. A client-supplied header of
//! that name is always removed first, so it can never be forged.
//!
//! The client is the last `X-Forwarded-For` entry: the address the Gateway
//! (Envoy) appended from the connection it accepted; earlier entries are
//! whatever the client sent.

use std::net::IpAddr;
use std::path::Path;

use http::HeaderMap;
use http::header::HeaderValue;
use maxminddb::{PathElement, Reader};

/// The header ployd-edge sets.
pub const COUNTRY_HEADER: &str = "x-ployd-ip-country";

/// A loaded database, or none.
#[derive(Default)]
pub struct Geo {
    reader: Option<Reader<Vec<u8>>>,
}

impl Geo {
    /// No database: no geo headers.
    pub fn none() -> Self {
        Self::default()
    }

    /// Opens the database at `path`; a missing or unreadable file is
    /// logged and means no geo headers (the edge serves regardless).
    pub fn open(path: Option<&Path>) -> Self {
        let Some(path) = path else {
            return Self::none();
        };
        match Reader::open_readfile(path) {
            Ok(r) => {
                crate::log(&format!(
                    "GeoIP database {} loaded ({})",
                    path.display(),
                    r.metadata().database_type
                ));
                Self { reader: Some(r) }
            }
            Err(e) => {
                crate::log(&format!(
                    "GeoIP database {} not loaded, no geo headers: {e}",
                    path.display()
                ));
                Self::none()
            }
        }
    }

    /// From database bytes (tests).
    pub fn from_bytes(b: Vec<u8>) -> Result<Self, maxminddb::MaxMindDbError> {
        Ok(Self {
            reader: Some(Reader::from_source(b)?),
        })
    }

    pub fn enabled(&self) -> bool {
        self.reader.is_some()
    }

    /// The country (ISO code) of ip, when the database has one.
    pub fn country(&self, ip: IpAddr) -> Option<String> {
        let r = self.reader.as_ref()?;
        let found = r.lookup(ip).ok()?;
        found
            .decode_path::<String>(&[PathElement::Key("country"), PathElement::Key("iso_code")])
            .ok()
            .flatten()
            .filter(|c| c.len() == 2 && c.bytes().all(|b| b.is_ascii_alphabetic()))
            .map(|c| c.to_ascii_uppercase())
    }

    /// Removes any client-supplied geo header, then sets the country of the
    /// client address when the database knows it.
    pub fn apply(&self, headers: &mut HeaderMap) {
        headers.remove(COUNTRY_HEADER);
        if !self.enabled() {
            return;
        }
        let Some(ip) = client_ip(headers) else {
            return;
        };
        if let Some(c) = self.country(ip)
            && let Ok(v) = HeaderValue::from_str(&c)
        {
            headers.insert(COUNTRY_HEADER, v);
        }
    }
}

/// The last X-Forwarded-For entry (across repeated headers), if it is an
/// IP address.
pub fn client_ip(headers: &HeaderMap) -> Option<IpAddr> {
    let last = headers
        .get_all("x-forwarded-for")
        .iter()
        .filter_map(|v| v.to_str().ok())
        .flat_map(|v| v.split(','))
        .map(str::trim)
        .rfind(|s| !s.is_empty())?;
    last.parse().ok()
}
