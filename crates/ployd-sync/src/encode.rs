// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Brotli and gzip variants of text assets.

use std::io::Write;

/// Brotli at its best setting (quality 11) is slow, about 1 MB/s, so files
/// above this size use quality 9, which is several times faster and within a
/// few percent of the size.
pub const BROTLI_MAX_QUALITY_LIMIT: usize = 2 * 1024 * 1024;

/// A variant is kept only if it is at most this share (in percent) of the
/// original; otherwise the edge serves the original.
pub const KEEP_IF_AT_MOST_PERCENT: usize = 95;

pub fn brotli(data: &[u8]) -> Vec<u8> {
    let quality = if data.len() <= BROTLI_MAX_QUALITY_LIMIT {
        11
    } else {
        9
    };
    let mut out = Vec::with_capacity(data.len() / 3 + 64);
    {
        let mut w = brotli::CompressorWriter::new(&mut out, 64 * 1024, quality, 22);
        w.write_all(data).expect("writing to a Vec cannot fail");
    }
    out
}

pub fn gzip(data: &[u8]) -> Vec<u8> {
    let mut w = flate2::write::GzEncoder::new(
        Vec::with_capacity(data.len() / 3 + 64),
        flate2::Compression::best(),
    );
    w.write_all(data).expect("writing to a Vec cannot fail");
    w.finish().expect("writing to a Vec cannot fail")
}

/// The variants worth keeping, as (`br` | `gzip`, bytes), in that order.
pub fn variants(data: &[u8]) -> Vec<(&'static str, Vec<u8>)> {
    let limit = data.len() * KEEP_IF_AT_MOST_PERCENT / 100;
    [("br", brotli(data)), ("gzip", gzip(data))]
        .into_iter()
        .filter(|(_, v)| v.len() <= limit)
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Read;

    #[test]
    fn round_trips_and_drops_useless_variants() {
        let text = "function hello() { return 'world'; }\n".repeat(200);
        let vs = variants(text.as_bytes());
        assert_eq!(vs.iter().map(|v| v.0).collect::<Vec<_>>(), ["br", "gzip"]);
        let mut back = String::new();
        brotli::Decompressor::new(&vs[0].1[..], 4096)
            .read_to_string(&mut back)
            .unwrap();
        assert_eq!(back, text);
        back.clear();
        flate2::read::GzDecoder::new(&vs[1].1[..])
            .read_to_string(&mut back)
            .unwrap();
        assert_eq!(back, text);

        // Incompressible bytes get no variants.
        let mut x = 0x9E37_79B9_7F4A_7C15u64;
        let noise: Vec<u8> = (0..4096)
            .map(|_| {
                x ^= x << 13;
                x ^= x >> 7;
                x ^= x << 17;
                (x >> 56) as u8
            })
            .collect();
        assert!(variants(&noise).is_empty());
    }
}
