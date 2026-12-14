#!/usr/bin/env bash
set -euo pipefail

cd -- "$(dirname -- "${BASH_SOURCE[0]}")"

# Local development uses the existing shared test account without SMS.
export WEB_URL="${WEB_URL:-http://127.0.0.1:5173}"
export API_URL="${API_URL:-http://127.0.0.1:8090}"
export APP_ENV=test
export TEST_LOGIN_USER_ID=publictestuser1
# Restored production data may contain real participants. Do not run scheduled
# reminders or use provider credentials in the local development server.
export DISABLE_REMINDERS=true
unset ELKS_API_USERNAME ELKS_API_PASSWORD

# Use the packaged export dependencies for local downloads when uv is available.
if [[ -z "${SPSS_PYTHON:-}" ]] && command -v uv >/dev/null 2>&1; then
  exec uv run --python 3.12 --with-requirements internal/answerexport/requirements.txt go run . serve --http=127.0.0.1:8090 --dev=false "$@"
fi
exec go run . serve --http=127.0.0.1:8090 --dev=false "$@"
