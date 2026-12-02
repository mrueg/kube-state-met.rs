//! Returns freed memory to the operating system after the stores' initial
//! syncs (Go: `internal/store/memory_release.go`, kubernetes/kube-state-metrics
//! PR #3231). An initial list holds a page of decoded objects per resource at
//! once; glibc keeps that peak mapped in its per-thread arenas after the
//! objects are dropped. musl's allocator unmaps freed memory itself, so there
//! the release does nothing.

use std::time::{Duration, Instant};

use tokio::sync::mpsc;
use tokio_util::sync::CancellationToken;

/// How long no store may finish its initial sync before memory is returned,
/// so that the stores of one run share a single release (Go's
/// `releaseMemoryDelay`).
const DELAY: Duration = Duration::from_secs(5);

/// Schedules a release; see [`MemoryReleaser::schedule`].
#[derive(Clone, Debug)]
pub struct MemoryReleaser(mpsc::UnboundedSender<()>);

impl MemoryReleaser {
    /// Starts the releaser of one run; it ends with `cancel`.
    pub fn spawn(cancel: CancellationToken) -> Self {
        let (tx, mut rx) = mpsc::unbounded_channel::<()>();
        tokio::spawn(async move {
            loop {
                tokio::select! {
                    () = cancel.cancelled() => return,
                    r = rx.recv() => if r.is_none() { return },
                }
                // Wait until DELAY passes without another schedule.
                loop {
                    tokio::select! {
                        () = cancel.cancelled() => return,
                        r = rx.recv() => if r.is_none() { break },
                        () = tokio::time::sleep(DELAY) => break,
                    }
                }
                let start = Instant::now();
                trim();
                if ksm_core::log::v(2) {
                    tracing::info!(
                        duration = ?start.elapsed(),
                        "Returned free memory to the operating system after the initial sync"
                    );
                }
            }
        });
        MemoryReleaser(tx)
    }

    /// Releases memory once [`DELAY`] has passed without another call. A
    /// store calls it after its first initial sync only: one whose watch keeps
    /// failing relists every few seconds.
    pub fn schedule(&self) {
        let _ = self.0.send(());
    }
}

#[cfg(all(target_os = "linux", target_env = "gnu"))]
#[expect(unsafe_code, reason = "glibc's malloc_trim has no safe binding")]
fn trim() {
    unsafe extern "C" {
        fn malloc_trim(pad: usize) -> std::ffi::c_int;
    }
    // SAFETY: malloc_trim takes no pointers and only returns unused memory of
    // glibc's own heaps; it is safe to call from any thread at any time.
    unsafe {
        malloc_trim(0);
    }
}

#[cfg(not(all(target_os = "linux", target_env = "gnu")))]
fn trim() {}
