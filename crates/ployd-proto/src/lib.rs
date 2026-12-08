// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Generated from `contracts/edge.proto`: the control stream between
//! ployd-api and ployd-edge. ployd-edge (WP-07) uses the client.

/// `ployd.edge.v1`.
pub mod edge {
    /// Version 1 of the edge control protocol.
    pub mod v1 {
        #![allow(clippy::all, missing_docs)]
        tonic::include_proto!("ployd.edge.v1");
    }
}

#[cfg(test)]
mod tests {
    use super::edge::v1::*;
    use prost::Message;

    #[test]
    fn snapshot_round_trips() {
        let snap = RouteSnapshot {
            revision: 7,
            routes: vec![Route {
                hostname: "web.apps.acme.com".into(),
                kind: EnvironmentKind::Production as i32,
                target: Some(route::Target::Spa(SpaTarget {
                    manifest_key: "manifests/rel_x.json".into(),
                    previous_manifest_keys: vec![],
                })),
                ..Default::default()
            }],
            ..Default::default()
        };
        let msg = SessionResponse {
            msg: Some(session_response::Msg::Snapshot(snap.clone())),
        };
        let back = SessionResponse::decode(msg.encode_to_vec().as_slice()).unwrap();
        assert_eq!(back.msg, Some(session_response::Msg::Snapshot(snap)));
    }

    #[test]
    fn client_type_exists() {
        // The tonic client compiles for ployd-edge to use.
        fn _assert<T>() {}
        _assert::<edge_control_service_client::EdgeControlServiceClient<tonic::transport::Channel>>(
        );
    }
}
