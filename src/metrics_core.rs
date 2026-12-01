use crate::{
    STOP_METRICS,
    config::{DynamicMetric, IngestorConfig, RedisConfig, RedisReadType},
    models::dynamic_metric_message::{
        DynamicMetricMessage, DynamicMetricMessageMetricsValue, DynamicMetricMessagePack,
    },
};

use futures::StreamExt;
use redis::{AsyncCommands, aio::MultiplexedConnection};
use std::{
    collections::HashMap,
    pin::Pin,
    sync::{Arc, atomic::Ordering},
};
use sysinfo::System;
use thiserror::Error;
use tokio::{
    spawn,
    sync::{Mutex, mpsc::UnboundedSender},
    task::JoinHandle,
    time::{self, Duration, Interval, sleep},
};

pub mod prometheus {
    include!(concat!(env!("OUT_DIR"), "/prometheus.rs"));
}
use prometheus::{Label, Sample, TimeSeries};

#[derive(Error, Debug)]
pub enum MetricError {
    #[error("Temporary error: {0}")]
    Retryable(String),
    #[error("Fatal error: {0}")]
    Fatal(String),
}

pub trait AsyncMetricFunc<A>: Send + Sync {
    fn call<'a>(&self, args: &'a mut A) -> PinMetricResultFut<'a>;
}

// #[async_trait]
impl<F, A> AsyncMetricFunc<A> for F
where
    F: Fn(&mut A) -> PinMetricResultFut + Send + Sync,
    A: Send,
{
    fn call<'a>(&self, args: &'a mut A) -> PinMetricResultFut<'a> {
        (self)(args)
    }
}

pub(crate) enum MetricOutput {
    NumericalSample(Sample),
    SampleForMultiplexing((i64, Vec<String>, Vec<String>)),
    DynamicStrForMultiplex((i64, String, String, Vec<String>)),
    MultipleSamples(Vec<(String, MetricOutput)>),
}

impl MetricOutput {
    pub fn to_timeseries(
        &self,
        mut labels: HashMap<String, String>,
        name: &str,
    ) -> Vec<TimeSeries> {
        match self {
            MetricOutput::NumericalSample(sample) => {
                vec![TimeSeries {
                    samples: vec![*sample],
                    labels: labels_from_hashmap(&labels),
                }]
            }
            MetricOutput::SampleForMultiplexing((
                timestamp,
                keys_to_multiplex,
                possible_values,
            )) => multiplex_samples(
                *timestamp,
                labels,
                keys_to_multiplex.to_vec(),
                possible_values.to_vec(),
            ),
            MetricOutput::MultipleSamples(samples) => samples
                .iter()
                .flat_map(|(n, s)| s.to_timeseries(append_submetric_name(n, &labels), name))
                .collect(),
            MetricOutput::DynamicStrForMultiplex((timestamp, subname, value, possible_values)) => {
                let full_name = name.to_string() + subname;
                labels.insert(full_name.clone(), value.into());
                multiplex_samples(
                    *timestamp,
                    labels,
                    vec![full_name],
                    possible_values.to_vec(),
                )
            }
        }
    }
}

pub(crate) type MetricFuncResult<'a> =
    Result<(MetricOutput, Option<HashMap<String, String>>), MetricError>;
pub(crate) type PinMetricResultFut<'a> =
    Pin<Box<dyn Future<Output = MetricFuncResult<'a>> + Send + 'a>>;
pub(crate) type SimpleMetricFunc = Arc<dyn AsyncMetricFunc<()> + Send>;
pub(crate) type SysMetricFunc = Arc<dyn AsyncMetricFunc<System> + Send>;
pub(crate) type RedisMetricFunc = Arc<dyn AsyncMetricFunc<MultiplexedConnection> + Send>;

pub(crate) type MetricLabels = HashMap<String, String>;
pub(crate) type MetricDefaultIntervalSeconds = Option<u32>;
pub(crate) type StaticMetricDefinition =
    (StaticMetricFunc, MetricLabels, MetricDefaultIntervalSeconds);
pub(crate) enum MetricDefinition {
    Static(StaticMetricDefinition),
    Dynamic(DynamicMetric),
}
pub(crate) type MetricDefinitions = Arc<HashMap<String, MetricDefinition>>;
pub(crate) type MetricFutures = Arc<Mutex<HashMap<String, JoinHandle<()>>>>;

#[derive(Clone)]
pub(crate) enum StaticMetricFunc {
    Simple(SimpleMetricFunc),
    Redis(RedisMetricFunc),
    System(SysMetricFunc),
}

impl From<SimpleMetricFunc> for StaticMetricFunc {
    fn from(value: SimpleMetricFunc) -> Self {
        StaticMetricFunc::Simple(value)
    }
}
impl From<SysMetricFunc> for StaticMetricFunc {
    fn from(value: SysMetricFunc) -> Self {
        StaticMetricFunc::System(value)
    }
}
impl From<RedisMetricFunc> for StaticMetricFunc {
    fn from(value: RedisMetricFunc) -> Self {
        StaticMetricFunc::Redis(value)
    }
}

pub(crate) fn sync_metric(result: MetricFuncResult) -> PinMetricResultFut {
    Box::pin(async move { result })
}

fn retryable_redis_error(operation: &str, key: &str, error: redis::RedisError) -> MetricError {
    MetricError::Retryable(format!("Redis {operation} failed for key {key}: {error}"))
}

// Return a Prometheus Sample struct for the given value with a timestamp of the current UTC time
pub(crate) fn numerical_sample_now(value: f64) -> MetricOutput {
    MetricOutput::NumericalSample(Sample {
        timestamp: chrono::Utc::now().timestamp_millis(),
        value,
    })
}
pub(crate) fn multiplex_samples(
    timestamp: i64,
    mut labels: MetricLabels,
    keys_to_multiplex: Vec<String>,
    possible_values: Vec<String>,
) -> Vec<TimeSeries> {
    let mut tss: Vec<TimeSeries> = vec![];

    let mut metric_values: Vec<(String, String)> = vec![];
    for k in keys_to_multiplex {
        if let Some(v) = labels.remove(&k) {
            metric_values.push((k, v));
        }
    }

    for (k, v) in &metric_values {
        for pv in &possible_values {
            let mut labs = labels.clone();
            labs.insert("__submetric_name__".into(), k.to_owned());
            labs.insert("__submetric_value__".into(), pv.to_owned());
            tss.push(TimeSeries {
                labels: labels_from_hashmap(&labs),
                samples: vec![Sample {
                    value: (pv == v) as usize as f64,
                    timestamp,
                }],
            });
        }
    }
    tss
}
pub(crate) fn labels_from_hashmap(labels: &MetricLabels) -> Vec<Label> {
    labels
        .iter()
        .map(|(k, v)| Label {
            name: k.into(),
            value: v.into(),
        })
        .collect()
}
pub(crate) fn append_submetric_name(submetric_name: &str, labels: &MetricLabels) -> MetricLabels {
    let name = labels.get("__name__").cloned().unwrap_or_default() + submetric_name;
    let mut labels = labels.clone();
    labels.insert("__name__".into(), name);
    labels
}

pub(crate) fn static_metric_def(
    func: impl Into<StaticMetricFunc>,
    name: impl Into<String>,
    (config, default_interval, extra_labels): (
        &'static IngestorConfig,
        MetricDefaultIntervalSeconds,
        Option<&[(&str, &str)]>,
    ),
) -> (String, MetricDefinition) {
    let name: String = name.into();
    let mut metric_labels: MetricLabels = config.default_labels();
    metric_labels.insert("__name__".into(), name.clone());
    if let Some(extend_labels) = extra_labels {
        metric_labels.extend(extend_labels.iter().map(|&(a, b)| (a.into(), b.into())));
    }
    (
        name,
        MetricDefinition::Static((func.into(), metric_labels, default_interval)),
    )
}

pub(crate) fn metric_spawner(
    tx: UnboundedSender<TimeSeries>,
    config: IngestorConfig,
    redis: MultiplexedConnection,
) -> impl FnMut((&String, &MetricDefinition)) -> (String, JoinHandle<()>) {
    let redis_url = config.redis.url.full_url();
    move |(name, definition)| match definition {
        MetricDefinition::Static((func, labels, default_interval)) => (
            name.clone(),
            spawn(metric_future(
                func.clone(),
                labels.clone(),
                config.metrics.interval_for_metric(name, *default_interval),
                redis_url.clone(),
                redis.clone(),
                tx.clone(),
            )),
        ),
        MetricDefinition::Dynamic(metric_config) => (
            name.clone(),
            spawn(dynamic_metric_future(
                {
                    let mut metric_labels: MetricLabels = config.default_labels();
                    metric_labels.insert("__name__".into(), name.clone());
                    metric_labels
                },
                metric_config.clone().clone(),
                redis_url.clone(),
                redis.clone(),
                config.redis.clone(),
                tx.clone(),
                name.clone(),
            )),
        ),
    }
}

/// Takes a metric function, its arguments, its repetition interval, a clone of the channel transmitter, and an owned
/// hashmap of the associated labels, and runs a loop awaiting the interval ticks which sends a prometheus/mimir
/// TimeSeries to the channel, ready for the consumer loop in metrics.rs to bundle and send to the database
async fn polling_metric_loop<Args>(
    func: Arc<dyn AsyncMetricFunc<Args>>,
    mut args: Args,
    mut interval: Interval,
    tx: UnboundedSender<TimeSeries>,
    labels: MetricLabels,
) -> () {
    loop {
        if STOP_METRICS.load(Ordering::Relaxed) {
            break;
        }
        interval.tick().await;
        let metric_res = func.call(&mut args).await;
        let (output, opt_extra_labels) = match metric_res {
            Err(MetricError::Fatal(msg)) => {
                println!("FATAL: {msg}");
                break;
            }
            Err(MetricError::Retryable(msg)) => {
                println!("WARNING: {msg}");
                continue;
            }
            Ok(res) => res,
        };
        let mut owned_labels = labels.clone();
        if let Some(extra_labels) = opt_extra_labels {
            owned_labels.extend(extra_labels);
        }
        let tss: Vec<TimeSeries> = output.to_timeseries(owned_labels, "polling_metric");
        for ts in tss {
            if tx.send(ts).is_err() {
                println!("TASK-FATAL: error transmitting metric to publisher channel");
                break;
            }
        }
    }
}

fn should_reconnect_redis_metric(msg: &str) -> bool {
    msg.starts_with("Redis ")
}

async fn open_multiplexed_redis_connection(
    redis_url: &str,
) -> Result<MultiplexedConnection, String> {
    let client = redis::Client::open(redis_url)
        .map_err(|error| format!("Failed to create Redis client for {redis_url}: {error}"))?;
    client
        .get_multiplexed_async_connection()
        .await
        .map_err(|error| {
            format!("Failed to open multiplexed Redis connection for {redis_url}: {error}")
        })
}

async fn polling_redis_metric_loop(
    func: RedisMetricFunc,
    mut redis: MultiplexedConnection,
    redis_url: String,
    mut interval: Interval,
    tx: UnboundedSender<TimeSeries>,
    labels: MetricLabels,
) {
    loop {
        if STOP_METRICS.load(Ordering::Relaxed) {
            break;
        }
        interval.tick().await;
        let metric_res = func.call(&mut redis).await;
        let (output, opt_extra_labels) = match metric_res {
            Err(MetricError::Fatal(msg)) => {
                println!("FATAL: {msg}");
                break;
            }
            Err(MetricError::Retryable(msg)) => {
                println!("WARNING: {msg}");
                if should_reconnect_redis_metric(&msg) {
                    match open_multiplexed_redis_connection(&redis_url).await {
                        Ok(new_redis) => {
                            println!("INFO: Reconnected metrics Redis client.");
                            redis = new_redis;
                        }
                        Err(reconnect_error) => {
                            println!("WARNING: {reconnect_error}");
                        }
                    }
                }
                continue;
            }
            Ok(res) => res,
        };
        let mut owned_labels = labels.clone();
        if let Some(extra_labels) = opt_extra_labels {
            owned_labels.extend(extra_labels);
        }
        let tss: Vec<TimeSeries> = output.to_timeseries(owned_labels, "polling_metric");
        for ts in tss {
            if tx.send(ts).is_err() {
                println!("TASK-FATAL: error transmitting metric to publisher channel");
                break;
            }
        }
    }
}

async fn polling_dynamic_redis_metric_loop(
    config: DynamicMetric,
    mut redis: MultiplexedConnection,
    redis_url: String,
    mut interval: Interval,
    tx: UnboundedSender<TimeSeries>,
    labels: MetricLabels,
) {
    loop {
        if STOP_METRICS.load(Ordering::Relaxed) {
            break;
        }
        interval.tick().await;
        let metric_res = dynamic_polling_metric(&mut (redis.clone(), config.clone())).await;
        let (output, opt_extra_labels) = match metric_res {
            Err(MetricError::Fatal(msg)) => {
                println!("FATAL: {msg}");
                break;
            }
            Err(MetricError::Retryable(msg)) => {
                println!("WARNING: {msg}");
                if should_reconnect_redis_metric(&msg) {
                    match open_multiplexed_redis_connection(&redis_url).await {
                        Ok(new_redis) => {
                            println!("INFO: Reconnected metrics Redis client.");
                            redis = new_redis;
                        }
                        Err(reconnect_error) => {
                            println!("WARNING: {reconnect_error}");
                        }
                    }
                }
                continue;
            }
            Ok(res) => res,
        };
        let mut owned_labels = labels.clone();
        if let Some(extra_labels) = opt_extra_labels {
            owned_labels.extend(extra_labels);
        }
        let tss: Vec<TimeSeries> = output.to_timeseries(owned_labels, "polling_metric");
        for ts in tss {
            if tx.send(ts).is_err() {
                println!("TASK-FATAL: error transmitting metric to publisher channel");
                break;
            }
        }
    }
}

/// Create a future for a given metric function.
pub(crate) async fn metric_future(
    metric_func: StaticMetricFunc,
    labels: HashMap<String, String>,
    interval: time::Interval,
    redis_url: String,
    redis: MultiplexedConnection,
    tx: UnboundedSender<TimeSeries>,
) {
    match metric_func {
        StaticMetricFunc::Simple(func) => polling_metric_loop(func, (), interval, tx, labels).await,
        StaticMetricFunc::Redis(func) => {
            polling_redis_metric_loop(func, redis, redis_url, interval, tx, labels).await
        }
        StaticMetricFunc::System(func) => {
            let system = System::new_all();
            polling_metric_loop(func, system, interval, tx, labels).await
        }
    }
}

fn parsing_error<T: std::fmt::Debug>(
    config: &DynamicMetric,
    val: T,
    detail: String,
) -> MetricError {
    MetricError::Retryable(format!(
        "Could not parse dynamically defined metric at {}: {val:?}. Detail: {detail}",
        config.key,
    ))
}

fn process_dynamic_message_value(
    val: &DynamicMetricMessageMetricsValue,
    ts: i64,
    name: &str,
) -> MetricOutput {
    match val {
        DynamicMetricMessageMetricsValue::StrDynamicMetricValue(val) => {
            match &val.possible_values {
                None => {
                    println!(
                        "WARNING: received deprecated string format dynamic metric without possible values, ignoring."
                    );
                    MetricOutput::MultipleSamples(vec![])
                }
                Some(possible_values) => MetricOutput::DynamicStrForMultiplex((
                    ts,
                    name.into(),
                    val.value.clone(),
                    possible_values.clone(),
                )),
            }
        }
        DynamicMetricMessageMetricsValue::IntDynamicMetricValue(val) => {
            MetricOutput::NumericalSample(Sample {
                value: val.value as f64,
                timestamp: ts,
            })
        }
        DynamicMetricMessageMetricsValue::FloatDynamicMetricValue(val) => {
            MetricOutput::NumericalSample(Sample {
                value: val.value,
                timestamp: ts,
            })
        }
        DynamicMetricMessageMetricsValue::BoolDynamicMetricValue(val) => {
            MetricOutput::NumericalSample(Sample {
                value: val.value as i8 as f64,
                timestamp: ts,
            })
        }
    }
}

fn process_dynamic_message<'a>(config: &'a DynamicMetric, raw_msg: &[u8]) -> MetricFuncResult<'a> {
    let msg: DynamicMetricMessage = rmp_serde::from_slice::<DynamicMetricMessagePack>(raw_msg)
        .map(|res| res.bec_codec.data)
        .map_err(|e| parsing_error(config, raw_msg, e.to_string()))?;
    Ok((
        MetricOutput::MultipleSamples(
            msg.metrics
                .iter()
                .map(|(name, val)| {
                    (
                        name.to_owned(),
                        process_dynamic_message_value(
                            &val.bec_codec.data,
                            msg.timestamp
                                .map(|t| (t * 1000.0) as i64)
                                .unwrap_or(chrono::Utc::now().timestamp_millis()),
                            name,
                        ),
                    )
                })
                .collect(),
        ),
        None,
    ))
}

fn dynamic_polling_metric<'a>(
    (redis, config): &'a mut (MultiplexedConnection, DynamicMetric),
) -> Pin<Box<dyn Future<Output = MetricFuncResult<'a>> + Send + 'a>> {
    Box::pin(async move {
        let val: Vec<u8> = redis
            .get(&config.key)
            .await
            .map_err(|e| retryable_redis_error("GET", &config.key, e))?;
        if val.is_empty() {
            Err(MetricError::Retryable(format!(
                "No value found at dynamically defined key: {:?}",
                &config.key
            )))
        } else {
            process_dynamic_message(config, &val)
        }
    })
}

/// Create a future for a given dynamic metric configuration.
pub(crate) async fn dynamic_metric_future(
    labels: HashMap<String, String>,
    config: DynamicMetric,
    redis_url: String,
    redis: MultiplexedConnection,
    redis_config: RedisConfig,
    tx: UnboundedSender<TimeSeries>,
    name: String,
) {
    match &config.read_type {
        RedisReadType::PubSub => {
            const PUBSUB_RETRY_DELAY: Duration = Duration::from_secs(5);

            loop {
                if STOP_METRICS.load(Ordering::Relaxed) {
                    break;
                }

                let client = match redis::Client::open(redis_config.url.full_url()) {
                    Ok(client) => client,
                    Err(error) => {
                        println!(
                            "WARNING: Could not connect pubsub metric {name} to redis: {error}"
                        );
                        sleep(PUBSUB_RETRY_DELAY).await;
                        continue;
                    }
                };
                let mut pubsub = match client.get_async_pubsub().await {
                    Ok(pubsub) => pubsub,
                    Err(error) => {
                        println!(
                            "WARNING: Could not create pubsub client for metric {name}: {error}"
                        );
                        sleep(PUBSUB_RETRY_DELAY).await;
                        continue;
                    }
                };
                // Use a fresh read connection on each subscription attempt: the original
                // metrics connection may have closed during a Redis outage.
                // Missing state, connection/GET errors, and invalid payloads are optional.
                if let Ok(mut snapshot_connection) = client.get_multiplexed_async_connection().await
                    && let Ok(Some(payload)) = snapshot_connection
                        .get::<_, Option<Vec<u8>>>(&config.key)
                        .await
                    && let Ok((output, extra_labels)) = process_dynamic_message(&config, &payload)
                {
                    let mut initial_labels = labels.clone();
                    if let Some(extra_labels) = extra_labels {
                        initial_labels.extend(extra_labels);
                    }
                    // A fetched snapshot describes current state, even when its stored
                    // message was published long ago. Live messages retain their timestamps.
                    let snapshot_timestamp = chrono::Utc::now().timestamp_millis();
                    for mut ts in output.to_timeseries(initial_labels, &name) {
                        for sample in &mut ts.samples {
                            sample.timestamp = snapshot_timestamp;
                        }
                        if tx.send(ts).is_err() {
                            return;
                        }
                    }
                }

                if let Err(error) = pubsub.subscribe(&config.key).await {
                    println!(
                        "WARNING: Could not subscribe pubsub metric {name} to {}: {error}",
                        &config.key
                    );
                    sleep(PUBSUB_RETRY_DELAY).await;
                    continue;
                }

                let mut messages = pubsub.on_message();
                while let Some(msg) = messages.next().await {
                    if STOP_METRICS.load(Ordering::Relaxed) {
                        return;
                    }
                    let payload: Vec<u8> = match msg.get_payload() {
                        Ok(payload) => payload,
                        Err(error) => {
                            println!(
                                "WARNING: Failed to extract payload for pubsub metric {name}: {error}"
                            );
                            continue;
                        }
                    };
                    let (output, opt_extra_labels) =
                        match process_dynamic_message(&config, &payload) {
                            Err(MetricError::Fatal(error_msg)) => {
                                println!("FATAL: {error_msg}");
                                return;
                            }
                            Err(MetricError::Retryable(error_msg)) => {
                                println!("WARNING: {error_msg}");
                                continue;
                            }
                            Ok(res) => res,
                        };
                    let mut owned_labels = labels.clone();
                    if let Some(extra_labels) = opt_extra_labels {
                        owned_labels.extend(extra_labels);
                    }
                    for ts in output.to_timeseries(owned_labels, &name) {
                        if tx.send(ts).is_err() {
                            println!("TASK-FATAL: error transmitting metric to publisher channel");
                            return;
                        }
                    }
                }

                println!("WARNING: Pubsub stream for metric {name} ended; reconnecting.");
                sleep(PUBSUB_RETRY_DELAY).await;
            }
        }
        RedisReadType::Poll(interval_config) => {
            polling_dynamic_redis_metric_loop(
                config.clone(),
                redis.clone(),
                redis_url,
                interval_config.into(),
                tx,
                labels,
            )
            .await
        }
    }
}

#[cfg(test)]
mod tests {
    use std::{cell::UnsafeCell, time::Duration};

    use crate::metrics_core::*;
    use futures::executor::block_on;
    use sysinfo::System;
    use tokio::time::interval;

    fn test_metric(_system: &mut System) -> PinMetricResultFut<'_> {
        sync_metric(Ok((
            MetricOutput::NumericalSample(Sample {
                value: 12.34,
                timestamp: 5678,
            }),
            None,
        )))
    }

    fn test_config() -> IngestorConfig {
        let test_str = "
[redis.url]
url = \"http://127.0.0.1\"
port = 12345

[loki]
auth = { username = \"test_user\", password = \"test_password\" }
url = \"http://127.0.0.1/api/v1/push\"

[metrics]
auth = { username = \"test_user\", password = \"test_password\" }
url = \"http://127.0.0.1\"
";
        toml::from_str(&test_str).unwrap()
    }

    #[test]
    fn test_sample_now() {
        let samp = numerical_sample_now(0.0);
        let ts = chrono::Utc::now().timestamp_millis();
        match samp {
            MetricOutput::NumericalSample(sample) => {
                dbg!(&sample.timestamp);
                dbg!(ts);
                assert!(sample.timestamp > (ts - 10_000)); // timestamp should be from the last ten seconds...
            }
            MetricOutput::SampleForMultiplexing(_) => panic!(),
            MetricOutput::MultipleSamples(_) => panic!(),
            MetricOutput::DynamicStrForMultiplex(_) => panic!(),
        }
    }

    #[test]
    fn test_create_metric_def() {
        let config: &'static mut IngestorConfig = Box::leak(Box::new(test_config()));
        let def = static_metric_def(
            Arc::new(test_metric) as SysMetricFunc,
            "test_metric",
            (config, None, None),
        );
        assert_eq!(def.0, "test_metric")
    }

    #[tokio::test(flavor = "multi_thread")]
    async fn test_sync_metric() {
        let mut sys = System::new();
        let result = block_on(test_metric(&mut sys)).unwrap().0;
        match result {
            MetricOutput::NumericalSample(sample) => {
                assert_eq!(sample.value, 12.34);
                assert_eq!(sample.timestamp, 5678);
            }
            MetricOutput::SampleForMultiplexing(_) => panic!(),
            MetricOutput::MultipleSamples(_) => panic!(),
            MetricOutput::DynamicStrForMultiplex(_) => panic!(),
        }
    }

    struct TestMetricEnds {
        count: Mutex<UnsafeCell<u16>>,
    }
    impl AsyncMetricFunc<()> for TestMetricEnds {
        fn call<'a>(&self, _: &'a mut ()) -> PinMetricResultFut<'a> {
            let lock_count_res = self.count.try_lock();
            if lock_count_res.is_err() {
                return sync_metric(Err(MetricError::Retryable("Busy".into())));
            }
            let mut lock_count = lock_count_res.unwrap();
            let x = lock_count.get_mut();
            let res = match x.clone() {
                0 => sync_metric(Err(MetricError::Retryable("Busy".into()))),
                1 => sync_metric(Ok((numerical_sample_now(1.0), None))),
                2 => sync_metric(Ok((numerical_sample_now(2.0), None))),
                3 => sync_metric(Ok((numerical_sample_now(3.0), None))),
                _ => sync_metric(Err(MetricError::Fatal("Finished".into()))),
            };
            *x += 1;
            res
        }
    }

    #[tokio::test(flavor = "multi_thread")]
    async fn test_polling_metric_loop() {
        let test_metric_count: Mutex<UnsafeCell<u16>> = Mutex::new(UnsafeCell::new(0));
        let tme = TestMetricEnds {
            count: test_metric_count,
        };
        let (tx, mut rx) = tokio::sync::mpsc::unbounded_channel::<TimeSeries>();
        let handle = spawn(polling_metric_loop(
            Arc::new(tme),
            (),
            interval(Duration::from_millis(1)),
            tx,
            HashMap::new(),
        ));
        let _ = handle.await;
        let mut results: Vec<TimeSeries> = Vec::new();
        rx.recv_many(&mut results, 4).await;
        assert_eq!(results.len(), 3)
    }
}
