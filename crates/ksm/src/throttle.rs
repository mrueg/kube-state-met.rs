//! client-go's client-side rate limit (`rest.Config` QPS 5, burst 10): a
//! token bucket per REST client, waited on before every request except
//! watches. kube-state-metrics leaves QPS at 0, so `clientset.NewForConfig`
//! shares no limiter and every group-version client (`CoreV1`, `AppsV1`, ...)
//! gets its own bucket; each custom resource has its own dynamic client
//! (`customResourceMetrics.CreateClient`), so its own bucket too.
//!
//! The only throttled requests of a store are the lists of `--object-limit`
//! (`crate::limited`): without it, client-go streams the initial list through
//! a watch (WatchList), which is not throttled either (ADR-011).

use std::collections::HashMap;
use std::sync::Arc;
use std::time::Duration;

use tokio::time::Instant;

/// `rest.DefaultQPS`.
const QPS: f64 = 5.0;
/// `rest.DefaultBurst`.
const BURST: f64 = 10.0;

/// The buckets of one API server client, keyed by REST client.
#[derive(Clone, Default)]
pub struct Throttle(Arc<parking_lot::Mutex<HashMap<String, Bucket>>>);

struct Bucket {
    tokens: f64,
    at: Instant,
}

impl Throttle {
    /// Waits for a token of `key`'s bucket. As with `rate.Limiter.Wait`, the
    /// token is reserved at once and the bucket may go negative, so waiters are
    /// served in the order they arrived.
    pub async fn wait(&self, key: &str) {
        let delay = self.reserve(key, Instant::now());
        if !delay.is_zero() {
            tracing::debug!(
                ?delay,
                key,
                "Waited before sending request (client-side throttling)"
            );
            tokio::time::sleep(delay).await;
        }
    }

    fn reserve(&self, key: &str, now: Instant) -> Duration {
        let mut buckets = self.0.lock();
        let b = buckets.entry(key.to_owned()).or_insert(Bucket {
            tokens: BURST,
            at: now,
        });
        let elapsed = now.saturating_duration_since(b.at).as_secs_f64();
        b.tokens = (b.tokens + elapsed * QPS).min(BURST) - 1.0;
        b.at = now;
        if b.tokens >= 0.0 {
            Duration::ZERO
        } else {
            Duration::from_secs_f64(-b.tokens / QPS)
        }
    }
}

/// The REST client a request goes through: its group-version for built-in
/// resources (`/api/v1`, `/apis/apps/v1`), and also its resource for a custom
/// resource (`dynamic`), whose client serves that resource only.
pub fn client_key(resource_url: &str, dynamic: bool) -> String {
    let segs: Vec<&str> = resource_url.trim_start_matches('/').split('/').collect();
    let gv = if segs.first() == Some(&"api") { 2 } else { 3 };
    let mut key = segs[..gv.min(segs.len())].join("/");
    if dynamic {
        let rest = &segs[gv.min(segs.len())..];
        let resource = match rest {
            ["namespaces", _, r, ..] => r,
            [r, ..] => r,
            [] => "",
        };
        key = format!("{key}/{resource}");
    }
    key
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn burst_then_qps() {
        let t = Throttle::default();
        let t0 = Instant::now();
        for _ in 0..10 {
            assert_eq!(t.reserve("api/v1", t0), Duration::ZERO);
        }
        // The 11th and 12th wait one and two token intervals.
        assert_eq!(t.reserve("api/v1", t0), Duration::from_millis(200));
        assert_eq!(t.reserve("api/v1", t0), Duration::from_millis(400));
        // Another client has its own bucket.
        assert_eq!(t.reserve("apis/apps/v1", t0), Duration::ZERO);
        // One second later five tokens came back, two of them owed.
        let t1 = t0 + Duration::from_secs(1);
        assert_eq!(t.reserve("api/v1", t1), Duration::ZERO);
        assert_eq!(t.reserve("api/v1", t1), Duration::ZERO);
        assert_eq!(t.reserve("api/v1", t1), Duration::ZERO);
        assert_eq!(t.reserve("api/v1", t1), Duration::from_millis(200));
        // Refills stop at the burst.
        let t2 = t1 + Duration::from_secs(60);
        for _ in 0..10 {
            assert_eq!(t.reserve("api/v1", t2), Duration::ZERO);
        }
        assert_eq!(t.reserve("api/v1", t2), Duration::from_millis(200));
    }

    #[test]
    fn keys() {
        assert_eq!(client_key("/api/v1/namespaces/d/pods", false), "api/v1");
        assert_eq!(client_key("/api/v1/nodes", false), "api/v1");
        assert_eq!(
            client_key("/apis/apps/v1/namespaces/d/deployments", false),
            "apis/apps/v1"
        );
        assert_eq!(
            client_key("/apis/apps/v1/deployments", false),
            "apis/apps/v1"
        );
        assert_eq!(
            client_key("/apis/example.com/v1/namespaces/d/foos", true),
            "apis/example.com/v1/foos"
        );
        assert_eq!(
            client_key("/apis/example.com/v1/foos", true),
            "apis/example.com/v1/foos"
        );
    }
}
