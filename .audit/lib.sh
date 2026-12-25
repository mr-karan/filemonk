# Helpers for plan.sh. Two binaries exist: base and head.
PGURL=postgres://filemonk:devpassword@127.0.0.1:55499
psqlx() { docker exec -i pg psql -v ON_ERROR_STOP=1 -U filemonk "$@"; }
newdb() { psqlx -q -d postgres -c "DROP DATABASE IF EXISTS $1 WITH (FORCE)" -c "CREATE DATABASE $1 TEMPLATE lab_big STRATEGY FILE_COPY"; }   # newdb NAME
serve() { # serve BIN DB PORT   (BIN is base or head); PID is left in $PID
  mkdir -p /tmp/store-$2
  env FILEMONK_DATABASE__AUTO_MIGRATE=true FILEMONK_DATABASE__URL="$PGURL/$2?sslmode=disable" FILEMONK_SERVER__PORT=$3 FILEMONK_SERVER__HOST=127.0.0.1 FILEMONK_SERVER__BASE_URL=http://localhost:$3 FILEMONK_AUTH__JWT_SECRET=bench-only-secret-0123456789abcdef FILEMONK_STORAGE__LOCAL__ROOT_DIR=/tmp/store-$2 FILEMONK_RATE_LIMIT__LOGIN_ATTEMPTS=0 $SERVE_ENV /tmp/$1 > /tmp/$1-$3.log 2>&1 &
  PID=$!; for i in $(seq 60); do curl -sf -o /dev/null http://localhost:$3/health && return; sleep 0.5; done; tail /tmp/$1-$3.log; return 1; }
login() { curl -s -o /dev/null -c /tmp/jar-$1-$2 -H "Origin: http://localhost:$1" --data-urlencode "email=$2@example.com" --data-urlencode "password=devpass123" http://localhost:$1/login; } # login PORT USER -> /tmp/jar-PORT-USER
