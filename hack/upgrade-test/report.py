#!/usr/bin/env python3
"""Write report.md from the logs of hack/upgrade-test.sh. Exit 1 when a check failed."""
import collections
import glob
import os
import statistics
import sys

out = sys.argv[1]
INTERVAL = float(os.environ.get("PROBE_INTERVAL", "0.2"))
TIMEOUT = 2.0  # of probe.py
# a gap below this is jitter of the probe and not an outage
NOISE = max(1.0, 3 * INTERVAL)
# A longer outage, or a change which a node sees later, fails the test.
MAX_GAP = float(os.environ.get("MAX_GAP", "3"))
MAX_CHANGE = float(os.environ.get("MAX_CHANGE", "15"))


def rows(name, sep=None):
    path = os.path.join(out, name)
    if not os.path.exists(path):
        return []
    with open(path) as f:
        return [line.rstrip("\n").split(sep) for line in f if line.strip()]


steps = [(float(t), " ".join(rest)) for t, *rest in rows("steps.log")]
rollout = [(float(r[0]), " ".join(r[1:4])) for r in rows("rollout.log")]
times = dict((name, t) for t, name in reversed(steps))
begin, end = times.get("baseline", 0), times.get("stop", float("inf"))


def step_of(t):
    current = "setup"
    for when, name in steps:
        if when > t:
            break
        current = name
    return current


def rollout_of(t):
    past = [(when, what) for when, what in rollout if when <= t]
    return "%s (%.0fs before)" % (past[-1][1], t - past[-1][0]) if past else ""


probes = collections.defaultdict(list)
for path in glob.glob(os.path.join(out, "probes", "*.log")):
    with open(path) as f:
        for line in f:
            parts = line.rstrip("\n").split("\t")
            if len(parts) == 4 and begin <= float(parts[0]) <= end:
                probes[parts[1]].append((float(parts[0]), parts[2]))

failures = [" ".join(r) for r in rows("failures.txt")]
table, denied = [], []
for name in sorted(probes):
    data = sorted(probes[name])
    if name.startswith("deny:"):
        hits = [t for t, result in data if result == "ok"]
        denied.append((name, len(data), len(hits), "%.1f" % (hits[0] - begin) if hits else "",
                       step_of(hits[0]) if hits else "", rollout_of(hits[0]) if hits else ""))
        if hits:
            failures.append("%s: %d denied connections succeeded" % (name, len(hits)))
        continue
    bad = sum(result == "fail" for _, result in data)
    breaks = sum(result == "break" for _, result in data)
    outages = []
    if name.startswith("long:"):
        oks = [t for t, result in data if result == "ok"]
        points = [begin] + oks + [end]
        outages = [(b - a, a) for a, b in zip(points, points[1:]) if b - a > NOISE]
    else:
        first = None
        for t, result in data:
            if result == "ok":
                if first is not None:
                    outages.append((t - first, first))
                    first = None
            elif first is None:
                first = t
        if first is not None:
            outages.append((data[-1][0] - first + INTERVAL, first))
        # a probe which stops running, as in a pod of a rebooted node, logs no failure
        points = [begin] + [t for t, _ in data] + [end]
        outages += [(b - a, a) for a, b in zip(points, points[1:]) if b - a > NOISE + TIMEOUT]
    longest, at = max(outages, default=(0, None))
    if longest > MAX_GAP:
        failures.append("%s: gap of %.1f s at %.0f s" % (name, longest, at - begin))
    table.append((name, len(data), bad, breaks, sum(g for g, _ in outages), longest, at))
    last = [result for t, result in data if t > end - 10]
    if not last or any(result != "ok" for result in last):
        failures.append("%s: not working at the end" % name)

lines = ["# Upgrade test report", ""]
lines += ["%s: %s" % (k, " ".join(v)) for k, *v in rows("args.txt")]
result_at = len(lines)

lines += ["", "## Steps", "", "| step | start (s) | length (s) |", "|---|---|---|"]
for (t, name), (next_t, _) in zip(steps, steps[1:] + [(steps[-1][0] if steps else 0, "")]):
    lines.append("| %s | %.0f | %.0f |" % (name, t - begin, next_t - t))

lines += ["", "## Rollout", "", "| component | node | first pod deleting (s) | last pod ready (s) |", "|---|---|---|---|"]
spans = {}
for t, what in rollout:
    component, node, event = what.split()
    if node == "-" or t < times.get("upgrade", end) or t > end:
        continue
    span = spans.setdefault((component, node), [None, None])
    if event in ("deleting", "gone") and span[0] is None:
        span[0] = t
    if event == "ready":
        span[1] = t
for (component, node), (a, b) in sorted(spans.items(), key=lambda s: s[1][0] or 0):
    lines.append("| %s | %s | %s | %s |" % (component, node, "%.0f" % (a - begin) if a else "", "%.0f" % (b - begin) if b else ""))

lines += ["", "## Traffic", "", "Times are seconds after the start of the baseline. A gap of a long: probe is a pause above %.1f s," % NOISE,
          "of the others the time from the first failed attempt to the next good one.", "",
          "| probe | attempts | failed | loss | breaks | outage (s) | longest gap (s) | at (s) | step | last rollout event |",
          "|---|---|---|---|---|---|---|---|---|---|"]
for name, n, bad, breaks, total, longest, at in sorted(table, key=lambda r: -r[5]):
    lines.append("| %s | %d | %d | %.2f%% | %d | %.1f | %.1f | %s | %s | %s |" % (
        name, n, bad, 100.0 * bad / n, breaks, total, longest,
        "%.0f" % (at - begin) if at else "", step_of(at) if at else "", rollout_of(at) if at else ""))

lines += ["", "## Denied by policy", "", "| probe | attempts | succeeded | first at (s) | step | last rollout event |", "|---|---|---|---|---|---|"]
lines += ["| %s | %d | %d | %s | %s | %s |" % d for d in denied]

events = collections.defaultdict(list)
for t, kind, node, latency, *rest in rows("events.log"):
    events[(step_of(float(t)).split()[0], kind, node)].append((None if latency == "timeout" else float(latency), float(t)))
    if latency == "timeout":
        failures.append("%s on %s: not seen in time, changed at %.0f s" % (kind, node, float(t) - begin))
lines += ["", "## Changes during the test", "",
          "Seconds from the change until the node sees it, by the step in which the change was made.", "",
          "| step | change | node | count | median | max | max at (s) | timeouts |", "|---|---|---|---|---|---|---|---|"]
order = [name.split()[0] for _, name in steps]
for (step, kind, node), values in sorted(events.items(), key=lambda e: (order.index(e[0][0]) if e[0][0] in order else -1, e[0][1:])):
    done = [v for v in values if v[0] is not None]
    worst = max(done, default=None)
    if worst and kind != "pod-delete" and worst[0] > MAX_CHANGE:
        failures.append("%s on %s: seen after %.1f s, changed at %.0f s" % (kind, node, worst[0], worst[1] - begin))
    lines.append("| %s | %s | %s | %d | %s | %s | %s | %d |" % (
        step, kind, node, len(values),
        "%.1f" % statistics.median(v for v, _ in done) if done else "",
        "%.1f" % worst[0] if worst else "", "%.0f" % (worst[1] - begin) if worst else "",
        len(values) - len(done)))

for name in ("checks.md",):
    path = os.path.join(out, name)
    if os.path.exists(path):
        with open(path) as f:
            lines += ["", f.read().rstrip()]

lines[result_at:result_at] = ["", "## Result", ""] + (["FAIL"] + ["- " + f for f in failures] if failures else ["PASS"])

with open(os.path.join(out, "report.md"), "w") as f:
    f.write("\n".join(lines) + "\n")
sys.exit(1 if failures else 0)
