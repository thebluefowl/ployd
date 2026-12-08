// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Compiles contracts/edge.proto with protox (pure Rust), so no protoc is
//! needed on the build machine.

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let proto = "../../contracts/edge.proto";
    println!("cargo:rerun-if-changed={proto}");
    let fds = protox::compile([proto], ["../../contracts"])?;
    tonic_prost_build::configure().compile_fds(fds)?;
    Ok(())
}
