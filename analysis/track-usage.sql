-- Read one complete set of private hourly access files once, in a fresh DuckDB process.
SET TimeZone = 'UTC';
CREATE TEMP TABLE requests AS
SELECT t::DATE AS utc_day,
       CASE WHEN track.owner IS NOT NULL THEN track.owner
            WHEN sub IS NULL THEN 'anonymous' ELSE 'unmapped' END AS account,
       status, track, status = 200 AND track IS NOT NULL AND NOT coalesce(track.incomplete, false) AS delivered
FROM read_json(getvariable('access_files'), format='newline_delimited', columns={
    't':'TIMESTAMPTZ','method':'VARCHAR','route':'VARCHAR','sub':'VARCHAR','status':'INTEGER',
    'track':'STRUCT(owner VARCHAR,vessel VARCHAR,first_day BIGINT,searched INTEGER,populated BIGINT[],points INTEGER,older_points INTEGER,step_ms BIGINT,simplified BOOLEAN,more BOOLEAN,incomplete BOOLEAN)'})
WHERE method='GET' AND route='/v1/vessels/{mmsi}/track';

-- Union inclusive date ranges without expanding a year into 365 rows for every call.
WITH intervals AS (
    SELECT utc_day, account, track.vessel AS vessel, track.first_day AS lo,
           track.first_day + track.searched AS hi
    FROM requests WHERE delivered AND track.owner IS NOT NULL AND track.searched > 0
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
    FROM requests WHERE delivered AND track.owner IS NOT NULL
), populated AS (
    SELECT utc_day, account, count(DISTINCT (vessel,day_id)) AS unique_populated
    FROM dates GROUP BY ALL
), totals AS (
    SELECT utc_day, account, count(*) AS attempts,
           countif(status<>200) AS non_200,
           countif(status=200 AND track IS NULL) AS unmeasured,
           countif(coalesce(track.incomplete,false)) AS incomplete,
           countif(delivered) AS completed,
           countif(delivered AND track.points=0) AS empty_results,
           countif(delivered AND coalesce(track.more,false)) AS truncated_results,
           sum(if(delivered,track.older_points,0)) AS older_points,
           sum(if(delivered,track.searched,0)) AS searched_per_call,
           sum(if(delivered,coalesce(len(track.populated),0),0)) AS populated_per_call,
           sum(if(delivered AND track.simplified,coalesce(len(track.populated),0),0)) AS simplified_days,
           sum(if(delivered AND NOT coalesce(track.simplified,false) AND track.step_ms<60000,
                  coalesce(len(track.populated),0),0)) AS subminute_days
    FROM requests GROUP BY ALL
)
SELECT totals.*,
       CASE WHEN account NOT IN ('anonymous','unmapped') THEN coalesce(vessels,0) END AS older_vessels,
       CASE WHEN account NOT IN ('anonymous','unmapped') THEN coalesce(unique_searched,0) END AS unique_searched,
       CASE WHEN account NOT IN ('anonymous','unmapped') THEN coalesce(unique_populated,0) END AS unique_populated
FROM totals LEFT JOIN searched USING (utc_day,account)
LEFT JOIN populated USING (utc_day,account)
ORDER BY utc_day, account;
