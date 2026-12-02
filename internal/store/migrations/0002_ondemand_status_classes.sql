-- Per-hour status class counters of the instant-mirror access logs, as in the
-- old od_stats_hourly (status_2xx..status_5xx).
ALTER TABLE ondemand_stats_hourly ADD COLUMN status_2xx INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ondemand_stats_hourly ADD COLUMN status_3xx INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ondemand_stats_hourly ADD COLUMN status_4xx INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ondemand_stats_hourly ADD COLUMN status_5xx INTEGER NOT NULL DEFAULT 0;
