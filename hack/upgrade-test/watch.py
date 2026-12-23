#!/usr/bin/env python3
"""Log when the pods of kube-system are created, get ready, restart and go: "time component node event pod"."""
import json
import subprocess
import time

known = {}
while True:
    try:
        items = json.loads(subprocess.check_output(["kubectl", "-n", "kube-system", "get", "pods", "-o", "json"], timeout=20))["items"]
    except (subprocess.SubprocessError, ValueError):
        time.sleep(1)
        continue
    now = time.time()
    current = {}
    for pod in items:
        name = pod["metadata"]["name"]
        statuses = pod.get("status", {}).get("containerStatuses", [])
        ready = bool(statuses) and all(s["ready"] for s in statuses) and "deletionTimestamp" not in pod["metadata"]
        restarts = sum(s["restartCount"] for s in statuses)
        component = name.rsplit("-", 2 if pod["metadata"].get("ownerReferences", [{}])[0].get("kind") == "ReplicaSet" else 1)[0]
        current[name] = (component, pod["spec"].get("nodeName", "-"), ready, restarts, "deletionTimestamp" in pod["metadata"])
    for name, (component, node, ready, restarts, deleting) in current.items():
        old = known.get(name)
        events = []
        if old is None:
            events.append("created")
        if ready and (old is None or not old[2]):
            events.append("ready")
        if old and old[2] and not ready and not deleting:
            events.append("notready")
        if deleting and (old is None or not old[4]):
            events.append("deleting")
        if old and restarts > old[3]:
            events.append("restart")
        for event in events:
            print("%.3f %s %s %s %s" % (now, component, node, event, name), flush=True)
    for name in known.keys() - current.keys():
        print("%.3f %s %s gone %s" % (now, known[name][0], known[name][1], name), flush=True)
    known = current
    time.sleep(1)
