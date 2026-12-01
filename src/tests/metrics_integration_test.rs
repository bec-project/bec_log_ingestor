use std::{collections::HashMap, sync::Arc, time::Duration};

use redis::Commands;
use testcontainers_modules::{
    redis::Redis,
    testcontainers::{ContainerAsync, runners::AsyncRunner},
};
use tokio::spawn;

use crate::{
    config::IngestorConfig,
    metrics::{metric_definitions, metrics_loop},
    metrics_core::{
        MetricDefinition, PinMetricResultFut, SimpleMetricFunc, dynamic_metric_future,
        numerical_sample_now, static_metric_def, sync_metric,
    },
};

// To run these tests, either a docker or podman socket should exist at $DOCKER_HOST or the default docker socket
// see https://rust.testcontainers.org/features/configuration/

async fn create_redis() -> (ContainerAsync<Redis>, String, u16) {
    let r = Redis::default().start().await.unwrap();
    let h: String = r.get_host().await.unwrap().to_string();
    let p: u16 = r.get_host_port_ipv4(6379).await.unwrap();
    (r, h, p)
}

fn config(
    redis_url: String,
    redis_port: u16,
    metrics_url: String,
    additional: &str,
) -> IngestorConfig {
    toml::from_str(
        (format!(
            r#"enable_logging=false

[redis]
chunk_size = 10
blocktime_millis = 1000
consumer_group = "log-ingestor"
consumer_id = "log-ingestor"

[redis.url]
url = "redis://{redis_url}"
port = {redis_port}

[loki]
url = "http://localhost"
auth = {{ username = "test-loki", password = "test-loki-password" }}
chunk_size = 100
beamline_name = "x99xa"

[metrics]
url = "{metrics_url}"
auth = {{ username = "test-mimir", password = "test-mimir-password" }}
watchdog_interval = {{ Secondly = 20 }}
publish_interval = {{ Millis = 5 }}

"#
        ) + additional)
            .as_str(),
    )
    .unwrap()
}

#[tokio::test(flavor = "multi_thread")]
async fn test_system_metrics_propagated() {
    tokio::time::timeout(Duration::from_secs(15), async {
        let mut server = mockito::Server::new_async().await;
        // 3 system metrics should be gathered and sent, bundle depends on timing
        // Repetition time is longer than test timeout so the maximum should be 3
        // requests.
        let mock = server
            .mock("POST", "/")
            .expect_at_least(1)
            .expect_at_most(3)
            .create();
        let (redis_container, redis_url, redis_port) = create_redis().await;
        let _ = redis_container.start().await;
        let config: &'static mut IngestorConfig =
            Box::leak(Box::new(config(redis_url, redis_port, server.url(), "")));

        let handle = spawn(metrics_loop(config, metric_definitions(config)));
        while !mock.matched_async().await {
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
        handle.abort();
        let _ = redis_container.stop_with_timeout(Some(0)).await;
        let _ = handle.await;
        mock.assert(); // check no more came after aborting
    })
    .await
    .unwrap()
}

fn dummy_metric(_: &mut ()) -> PinMetricResultFut<'_> {
    sync_metric(Ok((numerical_sample_now(0.0), None)))
}

const ENCODED_METRIC: &[u8; 228] = b"\x81\xad__bec_codec__\x83\xacencoder_name\xaaBECMessage\xa9type_name\xb4DynamicMetricMessage\xa4data\x83\xa8metadata\x80\xa7metrics\x81\xa1a\x81\xad__bec_codec__\x83\xacencoder_name\xa9BaseModel\xa9type_name\xb8_FloatDynamicMetricValue\xa4data\x82\xa5value\xcb@\x16\x00\x00\x00\x00\x00\x00\xa9type_name\xa5float\xa9timestamp\xcbA\xdal\xf1v\x86L\xcd";

#[tokio::test(flavor = "multi_thread")]
async fn test_dynamic_metrics() {
    let mut server = mockito::Server::new_async().await;
    // the first mock will be filled before the second starts receiving calls
    let mock = server.mock("POST", "/").expect(1).create();
    let mock2 = server.mock("POST", "/").expect(1).create();

    let test = tokio::time::timeout(Duration::from_secs(15), async {
        let (redis_container, redis_url, redis_port) = create_redis().await;
        let _ = redis_container.start().await;
        let config: &'static mut IngestorConfig = Box::leak(Box::new(config(
            redis_url,
            redis_port,
            server.url(),
            "
[metrics.dynamic]
dynamic_metric = { read_type = \"PubSub\", key = \"info/dynamic_metrics/test\" }
",
        )));
        let mut metrics: HashMap<String, MetricDefinition> = HashMap::from([static_metric_def(
            Arc::new(dummy_metric) as SimpleMetricFunc,
            "dummy_metric",
            (config, None, None),
        )]);
        metrics.extend(
            config
                .metrics
                .dynamic
                .iter()
                .map(|(n, dm)| (n.to_owned(), MetricDefinition::Dynamic(dm.clone()))),
        );

        let handle = spawn(metrics_loop(config, std::sync::Arc::new(metrics)));
        tokio::time::sleep(Duration::from_millis(100)).await;
        let mut conn = redis::Client::open(config.redis.url.full_url())
            .unwrap()
            .get_connection()
            .unwrap();
        // first mock receives the dummy metric, everything is running
        while !mock.matched_async().await {
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
        assert!(!mock2.matched_async().await);
        // publish to the dynamic metric
        let _: Result<String, _> = dbg!(conn.publish("info/dynamic_metrics/test", ENCODED_METRIC));
        // then receive a second call
        while !mock2.matched_async().await {
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
        handle.abort();
        let _ = redis_container.stop_with_timeout(Some(0)).await;
        let _ = handle.await;
    })
    .await;

    mock2.assert(); // check no more came after finishing

    test.unwrap();
}

async fn check_pubsub_initial_state(stored: Option<&[u8]>, wrong_type: bool) {
    tokio::time::timeout(Duration::from_secs(15), async {
        let (_container, host, port) = create_redis().await;
        let config = config(
            host,
            port,
            "http://localhost".into(),
            r#"
[metrics.dynamic]
initial_state = { read_type = "PubSub", key = "info/dynamic_metrics/initial_state" }
"#,
        );
        let client = redis::Client::open(config.redis.url.full_url()).unwrap();
        let mut redis = client.get_multiplexed_async_connection().await.unwrap();
        let key = &config.metrics.dynamic["initial_state"].key;
        if wrong_type {
            let _: usize = redis::AsyncCommands::lpush(&mut redis, key, "wrong type")
                .await
                .unwrap();
        } else if let Some(payload) = stored {
            let _: () = redis::AsyncCommands::set(&mut redis, key, payload)
                .await
                .unwrap();
        }
        let read_started = chrono::Utc::now().timestamp_millis();
        let (tx, mut rx) = tokio::sync::mpsc::unbounded_channel();
        let handle = spawn(dynamic_metric_future(
            HashMap::new(),
            config.metrics.dynamic["initial_state"].clone(),
            config.redis.url.full_url(),
            redis.clone(),
            config.redis.clone(),
            tx,
            "initial_state".into(),
        ));
        if stored == Some(ENCODED_METRIC.as_slice()) {
            let initial = rx.recv().await.unwrap();
            assert_eq!(initial.samples.len(), 1);
            assert_eq!(initial.samples[0].value, 5.5);
            assert!(
                (read_started..=chrono::Utc::now().timestamp_millis())
                    .contains(&initial.samples[0].timestamp)
            );
        }
        // Wait for subscription acknowledgement instead of relying on a fixed sleep.
        loop {
            let counts: Vec<(String, usize)> = redis::cmd("PUBSUB")
                .arg("NUMSUB")
                .arg(key)
                .query_async(&mut redis)
                .await
                .unwrap();
            if counts[0].1 == 1 {
                break;
            }
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
        assert!(rx.try_recv().is_err());
        let _: usize = redis::AsyncCommands::publish(&mut redis, key, ENCODED_METRIC.as_slice())
            .await
            .unwrap();
        let live = rx.recv().await.unwrap();
        assert_eq!(live.samples.len(), 1);
        assert_eq!(live.samples[0].value, 5.5);
        let published: crate::models::dynamic_metric_message::DynamicMetricMessagePack =
            rmp_serde::from_slice(ENCODED_METRIC).unwrap();
        let published_timestamp = (published.bec_codec.data.timestamp.unwrap() * 1000.0) as i64;
        assert_eq!(live.samples[0].timestamp, published_timestamp);
        handle.abort();
        let _ = handle.await;
    })
    .await
    .unwrap();
}

#[tokio::test]
async fn test_pubsub_get_emits_stored_state_then_live_updates() {
    check_pubsub_initial_state(Some(ENCODED_METRIC), false).await;
}

#[tokio::test]
async fn test_pubsub_get_missing_value_still_subscribes() {
    check_pubsub_initial_state(None, false).await;
}

#[tokio::test]
async fn test_pubsub_get_error_still_subscribes() {
    check_pubsub_initial_state(None, true).await;
}

#[tokio::test]
async fn test_pubsub_get_empty_value_still_subscribes() {
    check_pubsub_initial_state(Some(b""), false).await;
}

#[tokio::test]
async fn test_pubsub_get_invalid_value_still_subscribes() {
    check_pubsub_initial_state(Some(b"invalid"), false).await;
}

#[tokio::test]
async fn test_pubsub_get_refetches_stored_state_after_disconnect() {
    tokio::time::timeout(Duration::from_secs(30), async {
        let (_container, host, port) = create_redis().await;
        let config = config(
            host,
            port,
            "http://localhost".into(),
            r#"
[metrics.dynamic]
initial_state = { read_type = "PubSub", key = "info/dynamic_metrics/reconnect" }
"#,
        );
        let client = redis::Client::open(config.redis.url.full_url()).unwrap();
        let mut original = client.get_multiplexed_async_connection().await.unwrap();
        let original_id: i64 = redis::cmd("CLIENT")
            .arg("ID")
            .query_async(&mut original)
            .await
            .unwrap();
        let mut control = client.get_multiplexed_async_connection().await.unwrap();
        let key = &config.metrics.dynamic["initial_state"].key;
        let _: () = redis::AsyncCommands::set(&mut control, key, ENCODED_METRIC.as_slice())
            .await
            .unwrap();
        let (tx, mut rx) = tokio::sync::mpsc::unbounded_channel();
        let handle = spawn(dynamic_metric_future(
            HashMap::new(),
            config.metrics.dynamic["initial_state"].clone(),
            config.redis.url.full_url(),
            original,
            config.redis.clone(),
            tx,
            "initial_state".into(),
        ));
        assert_eq!(rx.recv().await.unwrap().samples[0].value, 5.5);
        loop {
            let counts: Vec<(String, usize)> = redis::cmd("PUBSUB")
                .arg("NUMSUB")
                .arg(key)
                .query_async(&mut control)
                .await
                .unwrap();
            if counts[0].1 == 1 {
                break;
            }
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
        let reconnect_started = chrono::Utc::now().timestamp_millis();
        // Disconnect the original read connection as well as the live subscription.
        let _: usize = redis::cmd("CLIENT")
            .arg("KILL")
            .arg("ID")
            .arg(original_id)
            .query_async(&mut control)
            .await
            .unwrap();
        let _: usize = redis::cmd("CLIENT")
            .arg("KILL")
            .arg("TYPE")
            .arg("pubsub")
            .query_async(&mut control)
            .await
            .unwrap();

        use crate::models::dynamic_metric_message::{
            DynamicMetricMessageMetricsValue, DynamicMetricMessagePack,
        };
        let mut updated: DynamicMetricMessagePack = rmp_serde::from_slice(ENCODED_METRIC).unwrap();
        let DynamicMetricMessageMetricsValue::FloatDynamicMetricValue(value) = &mut updated
            .bec_codec
            .data
            .metrics
            .get_mut("a")
            .unwrap()
            .bec_codec
            .data
        else {
            panic!("expected a floating-point metric");
        };
        value.value = 6.5;
        let payload = rmp_serde::to_vec_named(&updated).unwrap();
        // Change only stored state: no publication can deliver this value to the subscriber.
        let _: () = redis::AsyncCommands::set(&mut control, key, payload)
            .await
            .unwrap();
        let replay = rx.recv().await.unwrap();
        assert_eq!(replay.samples[0].value, 6.5);
        assert!(
            (reconnect_started..=chrono::Utc::now().timestamp_millis())
                .contains(&replay.samples[0].timestamp)
        );
        handle.abort();
        let _ = handle.await;
    })
    .await
    .unwrap();
}
