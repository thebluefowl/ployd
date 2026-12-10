// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! The hostname → route map: kept current by the control stream, bootstrapped
//! from the last-known-good copy on local disk and from `routes/current.json`
//! in object storage (the protojson form of `RouteSnapshot`,
//! `contracts/routes.schema.json`).

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::atomic::Ordering;
use std::sync::{Arc, RwLock};

use base64::Engine;
use ployd_proto::edge::v1 as pb;
use prost::Message;
use serde::Deserialize;
use serde_json::Value;
use tokio::sync::watch;

use crate::metrics::Metrics;

/// One immutable version of the route map; swapped whole on every change.
#[derive(Debug, Clone, Default)]
pub struct RouteTable {
    pub revision: u64,
    pub routes: HashMap<String, Arc<pb::Route>>,
    pub access_keys: Vec<pb::AccessKey>,
    pub settings: pb::EdgeSettings,
    pub generated_at: Option<prost_types::Timestamp>,
}

pub fn normalize_host(h: &str) -> String {
    let h = h.trim().trim_end_matches('.');
    // Strip a port, but keep a bracketed IPv6 literal whole.
    let h = if let Some(rest) = h.strip_prefix('[') {
        rest.split(']').next().unwrap_or(rest)
    } else {
        h.rsplit_once(':').map_or(h, |(host, _)| host)
    };
    h.to_ascii_lowercase()
}

impl RouteTable {
    pub fn from_snapshot(s: pb::RouteSnapshot) -> Self {
        RouteTable {
            revision: s.revision,
            routes: s
                .routes
                .into_iter()
                .map(|r| (normalize_host(&r.hostname), Arc::new(r)))
                .collect(),
            access_keys: s.access_keys,
            settings: s.settings.unwrap_or_default(),
            generated_at: s.generated_at,
        }
    }

    pub fn to_snapshot(&self) -> pb::RouteSnapshot {
        let mut routes: Vec<pb::Route> = self.routes.values().map(|r| (**r).clone()).collect();
        routes.sort_by(|a, b| a.hostname.cmp(&b.hostname));
        pb::RouteSnapshot {
            revision: self.revision,
            routes,
            generated_at: self.generated_at,
            access_keys: self.access_keys.clone(),
            settings: Some(self.settings.clone()),
        }
    }

    /// A copy with `u` applied.
    pub fn with_update(&self, u: pb::RouteUpdate) -> Self {
        let mut t = self.clone();
        t.revision = t.revision.max(u.revision);
        let host = normalize_host(&u.hostname);
        match u.route {
            Some(r) if !u.removed => {
                t.routes.insert(host, Arc::new(r));
            }
            _ => {
                t.routes.remove(&host);
            }
        }
        t
    }

    pub fn get(&self, host: &str) -> Option<&Arc<pb::Route>> {
        self.routes.get(host)
    }

    /// Manifest keys of a route's SPA target, current first.
    pub fn manifest_keys(route: &pb::Route) -> Vec<String> {
        match &route.target {
            Some(pb::route::Target::Spa(s)) => std::iter::once(s.manifest_key.clone())
                .chain(s.previous_manifest_keys.iter().take(3).cloned())
                .collect(),
            _ => Vec::new(),
        }
    }
}

/// The live route map and where it came from.
pub struct Routes {
    table: RwLock<Arc<RouteTable>>,
    persist: watch::Sender<Option<Arc<RouteTable>>>,
    metrics: Arc<Metrics>,
}

impl Routes {
    pub fn new(metrics: Arc<Metrics>) -> Self {
        Routes {
            table: RwLock::new(Arc::new(RouteTable::default())),
            persist: watch::Sender::new(None),
            metrics,
        }
    }

    pub fn current(&self) -> Arc<RouteTable> {
        Arc::clone(&self.table.read().unwrap())
    }

    pub fn is_loaded(&self) -> bool {
        self.metrics.ready.load(Ordering::Relaxed)
    }

    /// Makes `t` the route map and queues it for the disk copy.
    pub fn install(&self, t: RouteTable) {
        let t = Arc::new(t);
        self.metrics
            .route_revision
            .store(t.revision, Ordering::Relaxed);
        self.metrics
            .routes
            .store(t.routes.len() as u64, Ordering::Relaxed);
        self.metrics.route_updates.fetch_add(1, Ordering::Relaxed);
        *self.table.write().unwrap() = Arc::clone(&t);
        self.metrics.ready.store(true, Ordering::Relaxed);
        self.persist.send_replace(Some(t));
    }

    /// Notified on every installed map (the wake proxy waits on it).
    pub fn subscribe(&self) -> watch::Receiver<Option<Arc<RouteTable>>> {
        self.persist.subscribe()
    }

    /// Applies an update to the current map.
    pub fn update(&self, u: pb::RouteUpdate) {
        let next = self.current().with_update(u);
        self.install(next);
    }

    /// Writes every installed map to `<dir>/routes.pb`, latest wins, until
    /// the sender is dropped.
    pub fn spawn_persister(&self, dir: PathBuf) -> tokio::task::JoinHandle<()> {
        let mut rx = self.persist.subscribe();
        tokio::spawn(async move {
            while rx.changed().await.is_ok() {
                let Some(t) = rx.borrow_and_update().clone() else {
                    continue;
                };
                let bytes = t.to_snapshot().encode_to_vec();
                let dir = dir.clone();
                let res = tokio::task::spawn_blocking(move || save_disk(&dir, &bytes)).await;
                if let Ok(Err(e)) = res {
                    crate::log(&format!("saving last-known-good route map: {e}"));
                }
            }
        })
    }
}

const DISK_FILE: &str = "routes.pb";

fn save_disk(dir: &Path, bytes: &[u8]) -> std::io::Result<()> {
    std::fs::create_dir_all(dir)?;
    let tmp = dir.join(format!("{DISK_FILE}.tmp"));
    std::fs::write(&tmp, bytes)?;
    std::fs::File::open(&tmp)?.sync_all()?;
    std::fs::rename(&tmp, dir.join(DISK_FILE))
}

/// The last-known-good map from local disk, if there is a readable one.
pub fn load_disk(dir: &Path) -> Option<pb::RouteSnapshot> {
    let bytes = std::fs::read(dir.join(DISK_FILE)).ok()?;
    match pb::RouteSnapshot::decode(bytes.as_slice()) {
        Ok(s) => Some(s),
        Err(e) => {
            crate::log(&format!("ignoring unreadable {DISK_FILE}: {e}"));
            None
        }
    }
}

// ------------------------------------------------- routes/current.json (protojson)

#[derive(Deserialize, Default)]
#[serde(rename_all = "camelCase", default)]
struct JSnapshot {
    revision: Value,
    generated_at: Option<String>,
    routes: Vec<JRoute>,
    access_keys: Vec<JKey>,
    settings: Option<JSettings>,
}

#[derive(Deserialize, Default)]
#[serde(rename_all = "camelCase", default)]
struct JRoute {
    hostname: String,
    team_id: String,
    project_id: String,
    environment_id: String,
    kind: Value,
    release_id: String,
    spa: Option<JSpa>,
    server: Option<JServer>,
    protection: Option<JProtection>,
    rate_limit_rps: u32,
}

#[derive(Deserialize, Default)]
#[serde(rename_all = "camelCase", default)]
struct JSpa {
    manifest_key: String,
    previous_manifest_keys: Vec<String>,
}

#[derive(Deserialize, Default)]
#[serde(rename_all = "camelCase", default)]
struct JServer {
    service_host: String,
    service_port: u32,
    state: Value,
    static_mounts: Vec<JMount>,
    route_timeout_seconds: u32,
}

#[derive(Deserialize, Default)]
#[serde(rename_all = "camelCase", default)]
struct JMount {
    path_prefix: String,
    manifest_key: String,
}

#[derive(Deserialize, Default)]
#[serde(rename_all = "camelCase", default)]
struct JProtection {
    enabled: bool,
    team_id: String,
}

#[derive(Deserialize, Default)]
#[serde(rename_all = "camelCase", default)]
struct JKey {
    key_id: String,
    public_key: String,
    not_after: Option<String>,
}

#[derive(Deserialize, Default)]
#[serde(rename_all = "camelCase", default)]
struct JSettings {
    auth_url: String,
    wake_timeout_seconds: u32,
    traffic_report_seconds: u32,
}

fn uint(v: &Value) -> Result<u64, String> {
    match v {
        Value::Null => Ok(0),
        Value::Number(n) => n.as_u64().ok_or_else(|| format!("{n} is not a uint64")),
        Value::String(s) => s.parse().map_err(|_| format!("{s:?} is not a uint64")),
        v => Err(format!("{v} is not a uint64")),
    }
}

fn enum_value(v: &Value, by_name: fn(&str) -> Option<i32>) -> Result<i32, String> {
    match v {
        Value::Null => Ok(0),
        Value::Number(n) => n
            .as_i64()
            .map(|n| n as i32)
            .ok_or_else(|| format!("bad enum {n}")),
        Value::String(s) => by_name(s).ok_or_else(|| format!("unknown enum value {s:?}")),
        v => Err(format!("bad enum {v}")),
    }
}

pub fn parse_timestamp(s: &str) -> Result<prost_types::Timestamp, String> {
    let t = time::OffsetDateTime::parse(s, &time::format_description::well_known::Rfc3339)
        .map_err(|e| format!("timestamp {s:?}: {e}"))?;
    Ok(prost_types::Timestamp {
        seconds: t.unix_timestamp(),
        nanos: t.nanosecond() as i32,
    })
}

/// Parses `routes/current.json`.
pub fn parse_json(bytes: &[u8]) -> Result<pb::RouteSnapshot, String> {
    let j: JSnapshot = serde_json::from_slice(bytes).map_err(|e| e.to_string())?;
    let mut routes = Vec::with_capacity(j.routes.len());
    for r in j.routes {
        let target = match (r.spa, r.server) {
            (Some(s), None) => Some(pb::route::Target::Spa(pb::SpaTarget {
                manifest_key: s.manifest_key,
                previous_manifest_keys: s.previous_manifest_keys,
            })),
            (None, Some(s)) => Some(pb::route::Target::Server(pb::ServerTarget {
                service_host: s.service_host,
                service_port: s.service_port,
                state: enum_value(&s.state, |n| {
                    pb::ServerState::from_str_name(n).map(|v| v as i32)
                })?,
                static_mounts: s
                    .static_mounts
                    .into_iter()
                    .map(|m| pb::StaticMount {
                        path_prefix: m.path_prefix,
                        manifest_key: m.manifest_key,
                    })
                    .collect(),
                route_timeout_seconds: s.route_timeout_seconds,
            })),
            _ => {
                return Err(format!(
                    "route {:?} needs exactly one of spa, server",
                    r.hostname
                ));
            }
        };
        routes.push(pb::Route {
            hostname: r.hostname,
            team_id: r.team_id,
            project_id: r.project_id,
            environment_id: r.environment_id,
            kind: enum_value(&r.kind, |n| {
                pb::EnvironmentKind::from_str_name(n).map(|v| v as i32)
            })?,
            release_id: r.release_id,
            target,
            protection: r.protection.map(|p| pb::Protection {
                enabled: p.enabled,
                team_id: p.team_id,
            }),
            rate_limit_rps: r.rate_limit_rps,
        });
    }
    let mut access_keys = Vec::new();
    for k in j.access_keys {
        access_keys.push(pb::AccessKey {
            key_id: k.key_id,
            public_key: base64::engine::general_purpose::STANDARD
                .decode(k.public_key.as_bytes())
                .map_err(|e| format!("access key: {e}"))?,
            not_after: k.not_after.as_deref().map(parse_timestamp).transpose()?,
        });
    }
    Ok(pb::RouteSnapshot {
        revision: uint(&j.revision)?,
        routes,
        generated_at: j.generated_at.as_deref().map(parse_timestamp).transpose()?,
        access_keys,
        settings: j.settings.map(|s| pb::EdgeSettings {
            auth_url: s.auth_url,
            wake_timeout_seconds: s.wake_timeout_seconds,
            traffic_report_seconds: s.traffic_report_seconds,
        }),
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn hosts() {
        assert_eq!(normalize_host("Web.Apps.Acme.com:443"), "web.apps.acme.com");
        assert_eq!(normalize_host("web.example."), "web.example");
        assert_eq!(normalize_host("[::1]:8080"), "::1");
    }

    #[test]
    fn parses_the_contract_example_shape() {
        let json = br#"{
          "revision": "42",
          "generatedAt": "2026-12-08T10:00:00Z",
          "routes": [
            {"hostname": "Web.apps.acme.com", "teamId": "team_1", "projectId": "prj_1",
             "environmentId": "env_1", "kind": "ENVIRONMENT_KIND_PRODUCTION", "releaseId": "rel_1",
             "spa": {"manifestKey": "manifests/rel_01jf3vc12b4c6d8e0f2g4h6j8k.json",
                     "previousManifestKeys": ["manifests/rel_00000000000000000000000000.json"]}},
            {"hostname": "api.apps.acme.com", "teamId": "t", "projectId": "p", "environmentId": "e",
             "kind": "ENVIRONMENT_KIND_PREVIEW", "releaseId": "r",
             "server": {"serviceHost": "web.ployd-t-acme.svc", "servicePort": 3000, "state": "SERVER_STATE_SLEEPING"},
             "protection": {"enabled": true, "teamId": "t"}}
          ],
          "accessKeys": [{"keyId": "k1", "publicKey": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", "notAfter": "2027-01-01T00:00:00Z"}],
          "settings": {"authUrl": "https://ployd.acme.com/api/v1/edge/auth"}
        }"#;
        let s = parse_json(json).unwrap();
        assert_eq!(s.revision, 42);
        assert_eq!(s.routes.len(), 2);
        assert_eq!(s.routes[0].kind, pb::EnvironmentKind::Production as i32);
        assert_eq!(s.access_keys[0].public_key.len(), 32);
        let t = RouteTable::from_snapshot(s);
        let r = t.get("web.apps.acme.com").unwrap();
        assert_eq!(RouteTable::manifest_keys(r).len(), 2);
        // Round trip through the disk form.
        let back = RouteTable::from_snapshot(
            pb::RouteSnapshot::decode(t.to_snapshot().encode_to_vec().as_slice()).unwrap(),
        );
        assert_eq!(back.routes.len(), 2);
        assert_eq!(back.revision, 42);
    }

    #[test]
    fn updates_add_and_remove() {
        let t = RouteTable::default();
        let t = t.with_update(pb::RouteUpdate {
            revision: 3,
            hostname: "A.example".into(),
            route: Some(pb::Route {
                hostname: "a.example".into(),
                ..Default::default()
            }),
            removed: false,
        });
        assert!(t.get("a.example").is_some());
        assert_eq!(t.revision, 3);
        let t = t.with_update(pb::RouteUpdate {
            revision: 4,
            hostname: "a.example".into(),
            route: None,
            removed: true,
        });
        assert!(t.get("a.example").is_none());
    }
}
