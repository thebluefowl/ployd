// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Preview protection (decided D14: previews need a team member's session or
//! a signed, expiring share link; a project may make its previews public).
//!
//! `edge.proto` proposes (WP-14) that ployd-api signs access tokens with
//! Ed25519 and the edge checks them offline against the `AccessKey`s in the
//! route snapshot. The token format is not in the contract yet; this is the
//! edge's half of that proposal, and ployd-api's signer must match it:
//!
//! ```text
//! token   = "v1." key_id "." base64url(payload) "." base64url(signature)
//! payload = {"h": "<hostname>", "exp": <unix seconds>, "t": "<team id>"}
//! signed  = the bytes of  "v1." key_id "." base64url(payload)
//! ```
//!
//! A token is valid for one hostname until `exp`, signed by a key whose
//! `not_after` has not passed. `t` must equal the route's
//! `Protection.team_id`. The same token serves as the access cookie (after a
//! sign-in) and as a share link: both arrive at `/__ployd/auth?token=..`,
//! which sets the `__ployd_access` cookie for the hostname and redirects to
//! `return` (a path on the same hostname).

use base64::Engine;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use ed25519_dalek::{Signature, Verifier, VerifyingKey};
use ployd_proto::edge::v1 as pb;
use serde::Deserialize;

pub const COOKIE: &str = "__ployd_access";

#[derive(Deserialize)]
struct Payload {
    h: String,
    exp: i64,
    #[serde(default)]
    t: Option<String>,
}

/// Checks `token` for `host` (and `team`, when the route names one) at
/// `now` (unix seconds). Returns the token's expiry when it is valid.
pub fn verify(
    token: &str,
    keys: &[pb::AccessKey],
    host: &str,
    team: &str,
    now: i64,
) -> Result<i64, &'static str> {
    let mut parts = token.split('.');
    let (Some("v1"), Some(kid), Some(payload), Some(sig), None) = (
        parts.next(),
        parts.next(),
        parts.next(),
        parts.next(),
        parts.next(),
    ) else {
        return Err("malformed token");
    };
    let key = keys.iter().find(|k| k.key_id == kid).ok_or("unknown key")?;
    if key.not_after.as_ref().is_some_and(|t| t.seconds <= now) {
        return Err("key expired");
    }
    let pk: [u8; 32] = key
        .public_key
        .as_slice()
        .try_into()
        .map_err(|_| "bad key")?;
    let vk = VerifyingKey::from_bytes(&pk).map_err(|_| "bad key")?;
    let sig = URL_SAFE_NO_PAD.decode(sig).map_err(|_| "bad signature")?;
    let sig = Signature::from_slice(&sig).map_err(|_| "bad signature")?;
    let signed_len = token.len() - token.rsplit('.').next().map_or(0, str::len) - 1;
    vk.verify(&token.as_bytes()[..signed_len], &sig)
        .map_err(|_| "bad signature")?;
    let payload = URL_SAFE_NO_PAD.decode(payload).map_err(|_| "bad payload")?;
    let p: Payload = serde_json::from_slice(&payload).map_err(|_| "bad payload")?;
    if !p.h.eq_ignore_ascii_case(host) {
        return Err("wrong hostname");
    }
    if p.exp <= now {
        return Err("expired");
    }
    // A token without a team claim does not pass a route that names a team.
    if !team.is_empty() && p.t.as_deref() != Some(team) {
        return Err("wrong team");
    }
    Ok(p.exp)
}

/// The value of cookie `name` in a Cookie header.
pub fn cookie<'a>(header: &'a str, name: &str) -> Option<&'a str> {
    header.split(';').find_map(|c| {
        let (k, v) = c.trim().split_once('=')?;
        (k == name).then_some(v)
    })
}

/// The Cookie header without our access cookie, for proxied requests.
pub fn strip_cookie(header: &str) -> String {
    header
        .split(';')
        .map(str::trim)
        .filter(|c| !c.is_empty() && c.split_once('=').is_none_or(|(k, _)| k != COOKIE))
        .collect::<Vec<_>>()
        .join("; ")
}

/// Whether a route needs a valid access token.
pub fn protected(route: &pb::Route) -> bool {
    route.protection.as_ref().is_some_and(|p| p.enabled)
}

#[cfg(test)]
pub mod testing {
    //! Signs tokens the way ployd-api must, for tests.
    use super::*;
    use ed25519_dalek::{Signer, SigningKey};

    pub fn key(seed: u8, kid: &str) -> (SigningKey, pb::AccessKey) {
        let sk = SigningKey::from_bytes(&[seed; 32]);
        let ak = pb::AccessKey {
            key_id: kid.into(),
            public_key: sk.verifying_key().to_bytes().to_vec(),
            not_after: None,
        };
        (sk, ak)
    }

    pub fn sign(sk: &SigningKey, kid: &str, host: &str, team: Option<&str>, exp: i64) -> String {
        let mut p = serde_json::json!({"h": host, "exp": exp});
        if let Some(t) = team {
            p["t"] = t.into();
        }
        let head = format!("v1.{kid}.{}", URL_SAFE_NO_PAD.encode(p.to_string()));
        let sig = sk.sign(head.as_bytes());
        format!("{head}.{}", URL_SAFE_NO_PAD.encode(sig.to_bytes()))
    }
}

#[cfg(test)]
mod tests {
    use super::testing::*;
    use super::*;

    #[test]
    fn tokens() {
        let (sk, ak) = key(1, "k1");
        let (other, _) = key(2, "k1");
        let keys = vec![ak.clone()];
        let now = 1_000;
        let good = sign(&sk, "k1", "p.example", Some("team_a"), 2_000);
        assert_eq!(verify(&good, &keys, "p.example", "team_a", now), Ok(2_000));
        assert_eq!(verify(&good, &keys, "p.example", "", now), Ok(2_000));
        let no_team = sign(&sk, "k1", "p.example", None, 2_000);
        assert_eq!(
            verify(&no_team, &keys, "p.example", "team_a", now),
            Err("wrong team")
        );
        assert_eq!(
            verify(&good, &keys, "q.example", "team_a", now),
            Err("wrong hostname")
        );
        assert_eq!(
            verify(&good, &keys, "p.example", "team_b", now),
            Err("wrong team")
        );
        assert_eq!(
            verify(&good, &keys, "p.example", "team_a", 3_000),
            Err("expired")
        );
        let forged = sign(&other, "k1", "p.example", None, 2_000);
        assert_eq!(
            verify(&forged, &keys, "p.example", "", now),
            Err("bad signature")
        );
        assert_eq!(verify(&good, &[], "p.example", "", now), Err("unknown key"));
        let mut expired_key = ak;
        expired_key.not_after = Some(prost_types::Timestamp {
            seconds: 500,
            nanos: 0,
        });
        assert_eq!(
            verify(&good, &[expired_key], "p.example", "", now),
            Err("key expired")
        );
        assert_eq!(
            verify("v1.k1.x", &keys, "p.example", "", now),
            Err("malformed token")
        );
    }

    #[test]
    fn cookies() {
        let h = "a=1; __ployd_access=tok; b=2";
        assert_eq!(cookie(h, COOKIE), Some("tok"));
        assert_eq!(strip_cookie(h), "a=1; b=2");
    }
}
