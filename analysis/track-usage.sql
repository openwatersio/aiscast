-- Require one complete UTC day. Match the archive suffix and the timestamp of
-- each line, including hours with no track requests. A copied hour is ambiguous.
SET TimeZone = 'UTC';
CREATE TEMP TABLE access_hours AS
SELECT file, try_strptime(regexp_extract(file, '([0-9]{4}/[0-9]{2}/[0-9]{2}/[0-9]{2})[.]gz$', 1),
                          '%Y/%m/%d/%H') AS hour_start
FROM glob(getvariable('access_files'));
SET VARIABLE validated = (SELECT CASE WHEN count(*)<>24 OR count(DISTINCT hour_start)<>24 OR count(DISTINCT hour_start::DATE)<>1
            THEN error('Expected exactly 24 distinct YYYY/MM/DD/HH.gz files from one UTC day') ELSE true END
FROM access_hours);

-- One row per HTTP track request and per get_vessel_track call on /mcp. An MCP call that answered an error has
-- no measurement.
CREATE TEMP TABLE requests AS
WITH lines AS (
    SELECT filename, t, method, route, sub, status, track_owner, track, mcp_tracks
    FROM read_json(getvariable('access_files'), filename=true, format='newline_delimited', columns={
        't':'TIMESTAMPTZ','method':'VARCHAR','route':'VARCHAR','sub':'VARCHAR','status':'INTEGER',
        'track_owner':'VARCHAR',
        'track':'STRUCT(vessel VARCHAR,first_day BIGINT,searched INTEGER,populated BIGINT[],points INTEGER,older_points INTEGER,step_ms BIGINT,simplified BOOLEAN,more BOOLEAN,incomplete BOOLEAN,minutes STRUCT(returned_recent BIGINT,returned_older BIGINT,covered_recent BIGINT,covered_older BIGINT))',
        'mcp_tracks':'STRUCT(vessel VARCHAR,first_day BIGINT,searched INTEGER,populated BIGINT[],points INTEGER,older_points INTEGER,step_ms BIGINT,simplified BOOLEAN,more BOOLEAN,incomplete BOOLEAN,minutes STRUCT(returned_recent BIGINT,returned_older BIGINT,covered_recent BIGINT,covered_older BIGINT))[]'})
), checked AS (
    SELECT *, CASE WHEN t IS NULL OR date_trunc('hour',t) IS DISTINCT FROM hour_start
                THEN error('Wrong or missing timestamp in ' || file)
                ELSE method='GET' AND route='/v1/vessels/{mmsi}/track' END AS is_track
    FROM access_hours LEFT JOIN lines ON file=filename
), calls AS (
    SELECT file, t, sub, track_owner, status, false AS mcp, track FROM checked WHERE is_track
    UNION ALL
    SELECT file, t, sub, track_owner, status, true AS mcp, unnest(mcp_tracks) AS track
    FROM checked WHERE method='POST' AND route='/mcp'
)
SELECT t::DATE AS utc_day,
       coalesce(track_owner, CASE WHEN sub IS NULL THEN 'no_verified_key' ELSE 'unmapped' END) AS account,
       mcp, status, track, status=200 AND track IS NOT NULL AND NOT coalesce(track.incomplete,false) AS delivered
FROM calls
WHERE CASE WHEN track IS NULL THEN true
           WHEN (mcp OR status=200) AND length(track.vessel)>0 AND track.first_day IS NOT NULL
                AND track.searched BETWEEN 0 AND 367 AND track.step_ms>=0
                AND track.older_points BETWEEN 0 AND track.points
                AND (track.older_points=0)=(len(coalesce(track.populated,[]))=0)
                AND len(coalesce(track.populated,[]))<=track.older_points
                AND len(coalesce(track.populated,[]))=list_unique(coalesce(track.populated,[]))
                AND (len(coalesce(track.populated,[]))=0 OR (list_min(track.populated)>=track.first_day-1
                     AND list_max(track.populated)<=track.first_day+track.searched))
                AND (track.minutes IS NULL OR (
                     track.minutes.returned_recent BETWEEN 0 AND track.minutes.covered_recent
                     AND track.minutes.returned_older BETWEEN 0 AND track.minutes.covered_older
                     AND track.minutes.returned_recent+track.minutes.returned_older<=track.points
                     AND (track.points=0)=(track.minutes.returned_recent+track.minutes.returned_older=0))) THEN true
           ELSE error('Invalid track measurement in ' || file) END;

-- Union inclusive date ranges without expanding a year into 365 rows for every call.
WITH intervals AS (
    SELECT utc_day, account, track.vessel AS vessel, track.first_day AS lo,
           track.first_day + track.searched AS hi
    FROM requests WHERE delivered AND account NOT IN ('no_verified_key','unmapped') AND track.searched > 0
), covered AS (
    SELECT *, max(hi) OVER (PARTITION BY utc_day,account,vessel ORDER BY lo,hi
        ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING) AS prior_end
    FROM intervals
), searched AS (
    SELECT utc_day, account, count(DISTINCT vessel) AS vessels,
           sum(greatest(0,hi-greatest(lo,prior_end))) AS unique_searched
    FROM covered GROUP BY ALL
), dates AS (
    SELECT utc_day, account, track.vessel AS vessel, unnest(track.populated) AS day_id
    FROM requests WHERE delivered AND account NOT IN ('no_verified_key','unmapped')
), populated AS (
    SELECT utc_day, account, count(DISTINCT (vessel,day_id)) AS unique_populated
    FROM dates GROUP BY ALL
), totals AS (
    SELECT utc_day, account, count(*) AS attempts,
           countif(NOT mcp AND status<>200) AS non_200,
           countif(NOT mcp AND status=200 AND track IS NULL) AS unmeasured,
           countif(coalesce(track.incomplete,false)) AS incomplete,
           countif(delivered) AS completed,
           countif(mcp) AS mcp_attempts,
           countif(mcp AND track IS NULL) AS mcp_errors,
           countif(mcp AND delivered) AS mcp_completed,
           countif(delivered AND track.points=0) AS empty_results,
           countif(delivered AND coalesce(track.more,false)) AS truncated_results,
           sum(if(delivered,coalesce(len(list_filter(track.populated,lambda d: d<track.first_day OR d>=track.first_day+track.searched)),0),0)) AS outside_days,
           sum(if(delivered,track.older_points,0)) AS older_points,
           -- Minutes are summed over calls: a range asked for twice counts twice.
           countif(delivered AND track.minutes IS NULL) AS minutes_uncounted,
           sum(if(delivered,coalesce(track.minutes.covered_recent,0),0)) AS covered_recent_minutes,
           sum(if(delivered,coalesce(track.minutes.covered_older,0),0)) AS covered_older_minutes,
           sum(if(delivered,coalesce(track.minutes.returned_recent,0),0)) AS returned_recent_minutes,
           sum(if(delivered,coalesce(track.minutes.returned_older,0),0)) AS returned_older_minutes,
           sum(if(mcp AND delivered,coalesce(track.minutes.covered_recent+track.minutes.covered_older,0),0)) AS mcp_covered_minutes,
           sum(if(mcp AND delivered,coalesce(track.minutes.returned_recent+track.minutes.returned_older,0),0)) AS mcp_returned_minutes,
           sum(if(delivered,track.searched,0)) AS searched_per_call,
           sum(if(delivered,coalesce(len(track.populated),0),0)) AS populated_per_call,
           sum(if(delivered AND track.simplified,coalesce(len(track.populated),0),0)) AS simplified_days,
           sum(if(delivered AND NOT coalesce(track.simplified,false) AND track.step_ms<60000,
                  coalesce(len(track.populated),0),0)) AS subminute_days
    FROM requests GROUP BY ALL
)
SELECT totals.*,
       CASE WHEN account NOT IN ('no_verified_key','unmapped') THEN coalesce(vessels,0) END AS older_vessels,
       CASE WHEN account NOT IN ('no_verified_key','unmapped') THEN coalesce(unique_searched,0) END AS unique_searched,
       CASE WHEN account NOT IN ('no_verified_key','unmapped') THEN coalesce(unique_populated,0) END AS unique_populated
FROM totals LEFT JOIN searched USING (utc_day,account)
LEFT JOIN populated USING (utc_day,account)
ORDER BY utc_day, account;
