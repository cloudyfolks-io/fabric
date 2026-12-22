#!/usr/bin/env python3
"""Traffic for hack/upgrade-test.sh.

serve NAME              TCP 8000 and UDP 8001 echo, the answer starts with NAME
run CONF LOG            probe every "name kind host port" line of CONF until killed
wait KIND HOST PORT ... print the time at which a new connection succeeds (or fails)

A log line is "time<TAB>name<TAB>ok|fail|break<TAB>detail". For tcp, udp, frag
and dns the time is when the attempt started, for long when the answer arrived.
"""
import argparse
import asyncio
import itertools
import os
import struct
import sys
import time

INTERVAL = float(os.environ.get("PROBE_INTERVAL", "0.2"))
TIMEOUT = 2.0
FRAG_SIZE = 4000
sequence = itertools.count()


async def serve_tcp(name, reader, writer):
    try:
        while line := await reader.readline():
            writer.write(name.encode() + b" " + line)
            await writer.drain()
    except OSError:
        pass
    finally:
        writer.close()


class UdpEcho(asyncio.DatagramProtocol):
    def __init__(self, name):
        self.name = name

    def connection_made(self, transport):
        self.transport = transport

    def datagram_received(self, data, addr):
        self.transport.sendto(self.name.encode() + b" " + data, addr)


async def serve(name):
    await asyncio.start_server(lambda r, w: serve_tcp(name, r, w), "0.0.0.0", 8000)
    await asyncio.get_running_loop().create_datagram_endpoint(lambda: UdpEcho(name), local_addr=("0.0.0.0", 8001))
    await asyncio.Event().wait()


class Reply(asyncio.DatagramProtocol):
    def __init__(self):
        self.answer = asyncio.get_running_loop().create_future()

    def datagram_received(self, data, addr):
        if not self.answer.done():
            self.answer.set_result(data)

    def error_received(self, exc):
        if not self.answer.done():
            self.answer.set_exception(exc)


async def datagram(host, port, payload):
    transport, protocol = await asyncio.get_running_loop().create_datagram_endpoint(Reply, remote_addr=(host, port))
    try:
        transport.sendto(payload)
        return await protocol.answer
    finally:
        transport.close()


async def exchange(kind, host, port):
    """One new flow. Returns who answered, raises when nobody did."""
    token = b"%d-%d" % (os.getpid(), next(sequence))
    if kind == "tcp":
        reader, writer = await asyncio.open_connection(host, port)
        try:
            writer.write(token + b"\n")
            line = await reader.readline()
        finally:
            writer.close()
        peer, _, echo = line.strip().partition(b" ")
        if echo != token:
            raise ValueError("bad answer")
        return peer.decode()
    if kind in ("udp", "frag"):
        payload = token if kind == "udp" else token.ljust(FRAG_SIZE, b".")
        peer, _, echo = (await datagram(host, port, payload)).partition(b" ")
        if echo != payload:
            raise ValueError("bad answer of %d bytes" % len(echo))
        return peer.decode()
    if kind == "dns":
        # port is the name to resolve, A record
        ident = next(sequence) & 0xFFFF
        query = struct.pack(">HHHHHH", ident, 0x0100, 1, 0, 0, 0)
        query += b"".join(bytes([len(p)]) + p.encode() for p in port.split(".")) + b"\0\0\1\0\1"
        answer = await datagram(host, 53, query)
        rid, flags, _, count = struct.unpack(">HHHH", answer[:8])
        if rid != ident or flags & 0x000F or not count:
            raise ValueError("rcode %d, %d answers" % (flags & 0x000F, count))
        return "dns"
    raise ValueError("unknown kind " + kind)


def emit(out, when, name, result, detail=""):
    out.write("%.3f\t%s\t%s\t%s\n" % (when, name, result, detail))


async def attempt(out, name, kind, host, port):
    start = time.time()
    try:
        peer = await asyncio.wait_for(exchange(kind, host, port), TIMEOUT)
    except (OSError, ValueError, asyncio.TimeoutError) as e:
        emit(out, start, name, "fail", type(e).__name__)
    else:
        emit(out, start, name, "ok", peer)


async def repeat(out, name, kind, host, port):
    tasks = set()
    while True:
        task = asyncio.create_task(attempt(out, name, kind, host, port))
        tasks.add(task)
        task.add_done_callback(tasks.discard)
        await asyncio.sleep(INTERVAL)


async def long_lived(out, name, host, port):
    """One connection, kept as long as TCP keeps it, so that a stall is a gap and not a reconnect."""
    while True:
        try:
            reader, writer = await asyncio.wait_for(asyncio.open_connection(host, port), TIMEOUT)
        except (OSError, asyncio.TimeoutError) as e:
            emit(out, time.time(), name, "fail", "connect " + type(e).__name__)
            await asyncio.sleep(INTERVAL)
            continue
        try:
            while True:
                writer.write(b"%d\n" % next(sequence))
                await writer.drain()
                line = await asyncio.wait_for(reader.readline(), 60)
                if not line:
                    raise ConnectionError("closed")
                emit(out, time.time(), name, "ok", line.split()[0].decode())
                await asyncio.sleep(INTERVAL)
        except (OSError, asyncio.TimeoutError) as e:
            emit(out, time.time(), name, "break", type(e).__name__)
        finally:
            writer.close()


async def run(conf, log):
    out = open(log, "a", buffering=1)
    jobs = []
    with open(conf) as f:
        for line in f:
            name, kind, host, port = line.split()
            port = port if kind == "dns" else int(port)
            jobs.append(long_lived(out, name, host, port) if kind == "long" else repeat(out, name, kind, host, port))
    await asyncio.gather(*jobs)


async def wait(a):
    deadline = time.time() + a.timeout
    seen = 0
    while time.time() < deadline:
        start = time.time()
        try:
            peer = await asyncio.wait_for(exchange(a.kind, a.host, int(a.port)), 1)
            matched = not a.fail and (a.peer is None or peer == a.peer)
        except (OSError, ValueError, asyncio.TimeoutError):
            matched = a.fail > 0
        seen = seen + 1 if matched else 0
        if seen == 1:
            first = start if a.fail else time.time()
        # a denied state needs several failures in a row, one can be plain loss
        if seen >= max(a.fail, 1):
            print("%.3f" % first)
            return
        await asyncio.sleep(0.2)
    sys.exit(1)


def main():
    parser = argparse.ArgumentParser()
    sub = parser.add_subparsers(dest="cmd", required=True)
    sub.add_parser("serve").add_argument("name")
    r = sub.add_parser("run")
    r.add_argument("conf")
    r.add_argument("log")
    w = sub.add_parser("wait")
    w.add_argument("kind")
    w.add_argument("host")
    w.add_argument("port")
    w.add_argument("timeout", type=float)
    w.add_argument("--peer")
    w.add_argument("--fail", type=int, default=0)
    a = parser.parse_args()
    if a.cmd == "serve":
        asyncio.run(serve(a.name))
    elif a.cmd == "run":
        asyncio.run(run(a.conf, a.log))
    else:
        asyncio.run(wait(a))


if __name__ == "__main__":
    main()
