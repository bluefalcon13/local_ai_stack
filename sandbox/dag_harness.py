#!/usr/bin/env python3
"""Lightweight DAG & Gateway exercise harness for orchestrator-sandbox."""

import argparse
import json
import os
import sys
import time
import urllib.error
import urllib.request
from datetime import datetime, timezone
from pathlib import Path

SCENARIOS = {
    "health": None,
    "small-go": (
        "Create a small Go helper function `ClampInt(v, min, max int) int` with unit tests. "
        "Keep it to a single focused task."
    ),
    "monolith-trap": (
        "Build a complete distributed rate-limiter HTTP middleware with Redis backend, "
        "metrics, config loader, and full integration tests."
    ),
}


def http_json(method: str, url: str, payload: dict | None = None, timeout: int = 180) -> dict:
    data = json.dumps(payload).encode("utf-8") if payload is not None else None
    headers = {"Content-Type": "application/json"} if payload is not None else {}
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8"))


def check_health(base_url: str) -> None:
    health = http_json("GET", f"{base_url}/healthz", timeout=5)
    print(f"✅ Orchestrator health: {health}")
    try:
        workers = http_json("GET", f"{base_url}/api/v1/workers", timeout=5)
        print(f"✅ Workers: {json.dumps(workers)}")
    except Exception as exc:
        print(f"⚠️  Could not fetch /api/v1/workers: {exc}")


def run_chat_prompt(base_url: str, prompt: str, out_dir: Path) -> None:
    print(f"📤 Sending prompt to {base_url}/v1/chat/completions ...")
    req_body = {
        "model": "default",
        "messages": [{"role": "user", "content": prompt}],
        "stream": False,
    }
    (out_dir / "request.json").write_text(json.dumps(req_body, indent=2))

    t0 = time.monotonic()
    resp = http_json("POST", f"{base_url}/v1/chat/completions", req_body, timeout=300)
    elapsed = time.monotonic() - t0
    (out_dir / "response.json").write_text(json.dumps(resp, indent=2))
    print(f"📥 Response received in {elapsed:.2f}s -> {out_dir / 'response.json'}")

    # Snapshot latest plan state if one was created
    for plan_ref in ("active", "latest"):
        try:
            plan = http_json("GET", f"{base_url}/api/v1/plans/{plan_ref}", timeout=10)
            (out_dir / f"plan_{plan_ref}.json").write_text(json.dumps(plan, indent=2))
            print(f"📋 Captured plan_{plan_ref}.json")
        except urllib.error.HTTPError:
            pass


def main() -> int:
    parser = argparse.ArgumentParser(description="Exercise go-orchestrator inside sandbox.")
    parser.add_argument("--base-url", default="http://127.0.0.1:8080")
    parser.add_argument("--scenario", choices=sorted(SCENARIOS), default="health")
    parser.add_argument("--prompt", help="Custom prompt (overrides --scenario)")
    args = parser.parse_args()

    check_health(args.base_url)
    prompt = args.prompt or SCENARIOS[args.scenario]
    if not prompt:
        return 0

    stamp = datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ")
    out_dir = Path("/data/runs") / f"{stamp}_{args.scenario}"
    out_dir.mkdir(parents=True, exist_ok=True)
    run_chat_prompt(args.base_url, prompt, out_dir)
    return 0


if __name__ == "__main__":
    sys.exit(main())
