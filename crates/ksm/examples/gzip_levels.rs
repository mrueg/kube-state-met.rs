//! Times zlib-rs at each level (1-9) on a captured /metrics body, compressed the way
//! `pgzip` does it on one thread: 1 MiB chunks, each primed with the 32 KiB
//! before it and ended with a sync flush, one compressor reset per chunk.
//! Usage: cargo run --release --example gzip_levels -- BODY [ROUNDS]

use std::time::{Duration, Instant};

use flate2::{Compress, Compression, FlushCompress};

const CHUNK: usize = 1 << 20;
const WINDOW: usize = 32 * 1024;

fn compress(level: u32, body: &[u8]) -> Result<usize, flate2::CompressError> {
    let mut c = Compress::new(Compression::new(level), false);
    let mut total = 0;
    let mut out = Vec::with_capacity(CHUNK);
    for (i, chunk) in body.chunks(CHUNK).enumerate() {
        c.reset();
        if i > 0 {
            let start = i * CHUNK;
            c.set_dictionary(&body[start - WINDOW..start])?;
        }
        let before = c.total_in();
        loop {
            out.clear();
            let pos = (c.total_in() - before) as usize;
            c.compress_vec(&chunk[pos..], &mut out, FlushCompress::Sync)?;
            total += out.len();
            if (c.total_in() - before) as usize == chunk.len() && out.len() < out.capacity() {
                break;
            }
        }
    }
    Ok(total)
}

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let mut args = std::env::args().skip(1);
    let path = args.next().ok_or("usage: gzip_levels BODY [ROUNDS]")?;
    let rounds: usize = args.next().map_or(Ok(5), |r| r.parse())?;
    let body = std::fs::read(path)?;
    println!("body: {:.1} MB, best of {rounds}", body.len() as f64 / 1e6);
    println!("| compressor | level | size (MB) | ratio | time (ms) | MB/s |");
    println!("|---|---|---|---|---|---|");
    for level in 1..=9 {
        let mut best = Duration::MAX;
        let mut size = 0;
        for _ in 0..rounds {
            let t = Instant::now();
            size = compress(level, &body)?;
            best = best.min(t.elapsed());
        }
        println!(
            "| zlib-rs (pgzip) | {level} | {:.2} | {:.2}% | {:.0} | {:.0} |",
            size as f64 / 1e6,
            100.0 * size as f64 / body.len() as f64,
            best.as_secs_f64() * 1e3,
            body.len() as f64 / 1e6 / best.as_secs_f64()
        );
    }
    Ok(())
}
