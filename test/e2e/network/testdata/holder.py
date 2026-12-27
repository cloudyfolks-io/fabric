# Holds an address as MetalLB does in layer 2: it answers ARP for it with the MAC of the
# pod, and the address is on no interface. It does so while /tmp/holds exists. HTTP on
# port 8080 answers /hostname with the name of the pod and /clientip with the peer.
import http.server
import os
import socket
import struct
import subprocess
import sys
import threading
import time

vip = sys.argv[1]
iface = subprocess.check_output(["ip", "-o", "route", "show", "default"]).decode().split()[4]
own = subprocess.check_output(["ip", "-4", "-o", "addr", "show", iface]).decode().split()[3].split("/")[0]


class Answer(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        answer = "%s:%d" % self.client_address if self.path == "/clientip" else socket.gethostname()
        self.send_response(200)
        self.send_header("Content-Length", str(len(answer)))
        self.end_headers()
        self.wfile.write(answer.encode())


def arp(s, mac, op, dst, tha, tpa):
    address = socket.inet_aton(vip)
    s.send(dst + mac + b"\x08\x06" + struct.pack("!HHBBH", 1, 0x800, 6, 4, op) + mac + address + tha + tpa)


subprocess.check_call(["iptables", "-t", "nat", "-A", "PREROUTING", "-d", vip, "-j", "DNAT", "--to-destination", own])
server = http.server.ThreadingHTTPServer(("0.0.0.0", 8080), Answer)
threading.Thread(target=server.serve_forever, daemon=True).start()

s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(0x0806))
s.bind((iface, 0x0806))
mac = s.getsockname()[4]
s.settimeout(0.1)
held, announce, due = False, 0, 0.0
while True:
    now = time.monotonic()
    holds = os.path.exists("/tmp/holds")
    if holds and not held:
        announce, due = 5, now
    held = holds
    # Gratuitous ARP as MetalLB sends it when it takes an address over.
    if held and announce and now >= due:
        broadcast = b"\xff" * 6
        arp(s, mac, 1, broadcast, b"\0" * 6, socket.inet_aton(vip))
        arp(s, mac, 2, broadcast, broadcast, socket.inet_aton(vip))
        announce, due = announce - 1, now + 1.1
    try:
        frame = s.recv(64)
    except TimeoutError:
        continue
    if held and frame[20:22] == b"\x00\x01" and frame[38:42] == socket.inet_aton(vip) and frame[22:28] != mac:
        arp(s, mac, 2, frame[22:28], frame[22:28], frame[28:32])
