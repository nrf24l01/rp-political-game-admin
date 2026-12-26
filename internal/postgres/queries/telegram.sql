-- name: Outgoing :many
SELECT event_id::text AS event, subject, wire FROM bus_outbox b JOIN job j ON j.id=b.job_id
WHERE published_at IS NULL AND retry_at<=now() ORDER BY b.created_at,j.id LIMIT 20;

-- name: Published :exec
UPDATE bus_outbox SET published_at=now() WHERE event_id=$1::text::uuid;

-- name: Deferred :exec
UPDATE bus_outbox SET attempts=attempts+1,retry_at=now()+least(60,1<<least(6,attempts))*interval '1 second'
WHERE event_id=$1::text::uuid;

-- name: Seen :execrows
INSERT INTO tg_seen(bot_id,update_id) VALUES($1,$2) ON CONFLICT DO NOTHING;
