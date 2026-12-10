"""Derive demo timing from Vegeta responses and confirmed controller state."""
import datetime
import json
import pathlib
import sys


def timestamp(value):
    return datetime.datetime.fromisoformat(value.replace("Z", "+00:00"))


reports = pathlib.Path(sys.argv[1])
first_5xx = None
for line in sys.stdin:
    response = json.loads(line)
    if 500 <= response["code"] < 600:
        received = timestamp(response["timestamp"]) + datetime.timedelta(
            microseconds=response["latency"] / 1_000
        )
        first_5xx = received if first_5xx is None else min(first_5xx, received)

decision = timestamp(json.loads((reports / "rollback.decision.json").read_text())["at"])
stable = timestamp(json.loads((reports / "rollback.confirmed.json").read_text())["confirmed_at"])
if first_5xx is None or not first_5xx <= decision <= stable:
    raise SystemExit("expected a 5xx before the rollback decision and stable-only confirmation")

print(json.dumps({
    "first_observed_5xx_at": first_5xx.isoformat(),
    "rollback_decision_at": decision.isoformat(),
    "stable_only_confirmed_at": stable.isoformat(),
    "fault_to_decision_seconds": (decision - first_5xx).total_seconds(),
    "decision_to_stable_only_seconds": (stable - decision).total_seconds(),
}, indent=2))
