"""Cross-worker TCP and UDP echo fixtures shared by the native kind tests."""

SERVER = r'''
import os, socketserver, threading

def echo(handler):
    for line in handler.rfile:
        os.write(1, line)
        handler.wfile.write(line)

class TCP(socketserver.StreamRequestHandler):
    handle = echo

class UDP(socketserver.DatagramRequestHandler):
    handle = echo

with socketserver.UDPServer(("0.0.0.0", 18080), UDP) as udp:
    threading.Thread(target=udp.serve_forever, daemon=True).start()
    with socketserver.ThreadingTCPServer(("0.0.0.0", 18080), TCP) as tcp:
        tcp.serve_forever()
'''

def fixtures(namespace, tenant, worker, backend, run):
    labels = {"misokube.com/tenant": tenant, "misokube.com/managed": "true",
              "misokube.com/quota-test": run, "pod-security.kubernetes.io/enforce": "baseline"}
    yield {"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": namespace, "labels": labels}}
    for name, node, program in (("client", worker, "import time; time.sleep(600)"), ("echo", backend, SERVER)):
        yield {"apiVersion": "v1", "kind": "Pod",
               "metadata": {"namespace": namespace, "name": name, "labels": {"app": name}},
               "spec": {"nodeSelector": {"kubernetes.io/hostname": node}, "automountServiceAccountToken": False,
                        "terminationGracePeriodSeconds": 1, "containers": [
                            {"name": "probe", "image": "python:3.12-alpine", "command": ["python", "-u", "-c", program]}]}}
    yield {"apiVersion": "v1", "kind": "Service", "metadata": {"namespace": namespace, "name": "echo"},
           "spec": {"selector": {"app": "echo"}, "ports": [
               {"name": p.lower(), "protocol": p, "port": 8080, "targetPort": 18080} for p in ("UDP", "TCP")]}}
