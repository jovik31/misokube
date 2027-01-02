#!/usr/bin/env python3

import argparse
from contextlib import contextmanager
import importlib.util
import ipaddress
import json
import os
from pathlib import Path
import re
import shlex
import subprocess
import uuid

parser = argparse.ArgumentParser(description="Join and remove a fresh worker in a disposable kind cluster")
parser.add_argument("--context", required=True)
parser.add_argument("--platform-namespace", default="misokube-system")
parser.add_argument("--tenant", action="append", required=True, metavar="RELEASE=KUBECONFIG")
parser.add_argument("--artifacts", required=True, type=Path)
parser.add_argument("--mode", choices=("graceful", "abrupt"), default="graceful")
args = parser.parse_args()
if not args.context.startswith("kind-"):
    parser.error("use a disposable kind context")
configs = {}
for item in args.tenant:
    name, separator, path = item.partition("=")
    if not separator or not name or not path or name in configs or name == "host":
        parser.error("use a distinct release name and kubeconfig for each tenant")
    configs[name] = Path(path).resolve()
if len(configs) < 2:
    parser.error("provide at least two tenants")
artifacts = args.artifacts
artifacts.mkdir(mode=0o700, parents=True)
spec = importlib.util.spec_from_file_location('vcluster_scale', Path(__file__).with_name('vcluster-scale.py'))
scale = importlib.util.module_from_spec(spec)
spec.loader.exec_module(scale)
review = scale.review
cluster = args.context.removeprefix("kind-")
control_plane = f'{cluster}-control-plane'
test_id = uuid.uuid4().hex[:8]
joined = f'{cluster}-extra-{test_id}'
tenants = tuple(configs)
review.CONTEXT = args.context
review.PLATFORM_NAMESPACE = args.platform_namespace
review.CONFIGS = {**configs, "host": None}
review.RELEASES = {name: name for name in tenants}
review.HOST_NAMESPACES = {name: f'misokube-{name}' for name in tenants}
review.TENANTS = {}
review.NS = f'node-life-{test_id}'
kube = review.kube


def docker(*args):
    return review.command(('docker', *args), timeout=45)


def host_json(*args):
    return json.loads(kube('host', *args, '-o', 'json'))


def check_assignment(tenant, workers, ready=True):
    item = host_json('get', 'tenant', tenant)
    status = item.get('status', {})
    condition = next((entry for entry in status.get('conditions', []) if entry['type'] == 'Assigned'), {})
    if (condition.get('observedGeneration') != item['metadata']['generation'] or
            condition.get('status') != ('True' if ready else 'False') or
            set(status.get('assignedNodes', [])) != set(workers)):
        raise LookupError(f'{tenant} assignment has not converged')
    return status


def set_zones(workers):
    for tenant in tenants:
        kube('host', 'patch', 'tenant', tenant, '--type=merge', '-p', json.dumps({'spec': {'zones': len(workers)}}))
    return {tenant: review.wait_for(f'{tenant} assignment', lambda: check_assignment(tenant, workers), timeout=120)
            for tenant in tenants}


def peers(workers, cidr, address, present):
    snapshots = {}
    for worker in workers:
        route = json.loads(docker('exec', worker, 'ip', '-j', 'route', 'show', 'dev', 'misokube-vxlan0'))
        fdb = json.loads(docker('exec', worker, 'bridge', '-j', 'fdb', 'show', 'dev', 'misokube-vxlan0'))
        if any(item.get('dst') == cidr for item in route) != present:
            return None
        if any(item.get('dst') == address for item in fdb) != present:
            return None
        snapshots[worker] = {'route': route, 'fdb': fdb}
    return snapshots


def save(name, value):
    (artifacts / f'{name}.json').write_text(json.dumps(value, indent=2) + '\n')


def measure_stage(stage, state, failures, retired=None):
    try:
        scale.run_matrix(artifacts, stage, state, retired or {})
    except RuntimeError:
        record = artifacts / f'{stage}.json'
        if not record.is_file() or not json.loads(record.read_text())['summary']['failures']:
            raise
        failures.append(stage)
        print(f'{stage} traffic probes failed. Continuing the lifecycle checks for evidence.', flush=True)


def check_native_worker(added, worker=joined, stage='joined'):
    if (kube('host', '-n', 'kube-system', 'get', 'daemonset', 'kube-proxy', '--ignore-not-found', '-o', 'name')
            or kube('host', 'get', 'pods', '-A', '-l', 'k8s-app=kube-proxy', '-o', 'name')):
        raise RuntimeError('unexpected kube-proxy workload after worker join')
    api = host_json('get', 'service', 'kubernetes', '-n', 'default')['spec']['clusterIP']
    dns = host_json('get', 'service', 'kube-dns', '-n', 'kube-system')['spec']['clusterIP']
    required = {f'tcp/{api}:443', f'tcp/{dns}:53', f'udp/{dns}:53'}
    sources = {state['pods'][name]['ip'] for state in added.values() for name in ('client-3', 'backend-3-0')}
    status = review.bpf_status(worker)
    if not required.issubset(status['hostFrontends']) or not sources.issubset(status['sources']):
        raise RuntimeError(f'{worker} is missing native API, DNS or tenant source grants')
    if not status['counters']['authorize_service_request']:
        raise RuntimeError(f'{worker} did not authorize any Service packets')

    # The release node image has no debug tools. Scrape the host loopback
    # endpoint from the Alpine NodeAgent itself, using its deployed setting.
    port = review.daemon_exec(worker, 'sh', '-c', 'echo "${MISOKUBE_SERVICE_METRICS_PORT:-0}"')
    requested = os.environ.get('MISOKUBE_SERVICE_METRICS_PORT')
    if requested and port != requested:
        raise RuntimeError(f'{worker} has metrics port {port}, expected {requested}')
    if port != '0':
        if not port.isdecimal() or not 1024 <= int(port) <= 65535:
            raise RuntimeError(f'{worker} has an invalid metrics port')

        def healthy():
            output = review.daemon_exec(worker, 'wget', '-qO-', '-T', '5', '-Y', 'off',
                                        f'http://127.0.0.1:{port}/metrics')
            expected = {f'misokube_service_lease_active{{node="{worker}"}} 1'}
            expected.update(f'misokube_service_collection_success{{collector="{name}",node="{worker}"}} 1'
                            for name in ('stats', 'maps'))
            return expected.issubset(output.splitlines())

        review.wait_for('joined worker metrics and Service lease', healthy)
    save(f'{stage}-ebpf', {'node': worker, 'mapID': status['mapID'], 'leaseActive': status['leaseActive'],
                         'hostFrontends': sorted(required), 'tenantSources': sorted(sources),
                         'counters': status['counters'], 'metricsPort': int(port)})


def moving_generation(client, endpoint):
    # Backend IP changes can keep the same Service generation. Require both
    # translations to point to the current endpoint on the client worker.
    status = review.bpf_status(client['worker'])
    generation = status['generations'].get(endpoint['vip'])
    protocols = {f['protocol'] for f in status['flows']
                 if f['client'].split(':')[0] == client['ip']
                 and f['frontend'] == f"{endpoint['vip']}:8080"
                 and f['backend'] == f"{endpoint['address']}:18080"
                 and f['generation'] == generation}
    if not generation or protocols != {'tcp', 'udp'}:
        raise LookupError('current TCP and UDP translations for moving Service are missing')
    return generation


@contextmanager
def disposable_worker(worker, source):
    if kube('host', 'get', f'node/{worker}', '--ignore-not-found', '-o', 'name'):
        raise RuntimeError(f'refusing to reuse an existing node {worker}')
    image = docker('inspect', '-f', '{{.Config.Image}}', source)
    # kubeadm looks for the running kernel's configuration inside the node.
    config = Path('/boot') / f'config-{os.uname().release}'
    mounts = ['--mount', f'type=bind,src={config},dst={config},readonly'] if config.is_file() else []
    docker('run', '-d', '--name', worker, '--hostname', worker, '--label', f'io.x-k8s.kind.cluster={cluster}',
           '--label', 'io.x-k8s.kind.role=worker', '--network', 'kind', '--privileged', '--security-opt',
           'seccomp=unconfined', '--security-opt', 'apparmor=unconfined', '--security-opt', 'label=disable',
           '--cgroupns=private', '--tmpfs', '/run', '--tmpfs', '/tmp', '--volume', '/var', '--volume',
           '/lib/modules:/lib/modules:ro', *mounts, '--restart', 'on-failure', image)
    try:
        review.wait_for('fresh worker container runtime', lambda: docker('exec', worker, 'sh', '-ec',
            'systemctl is-active --quiet containerd && test ! -x /opt/cni/bin/tenantcni && echo ready'))
        helper = Path(__file__).with_name('kind-release-registry.sh')
        review.command(('bash', helper, cluster, '5005', worker), timeout=75)
        yield
    except Exception:
        logs = subprocess.run(('docker', 'logs', '--tail', '150', worker),
                              text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=15)
        (artifacts / ('worker-startup.log' if worker == joined else 'replacement-startup.log')).write_text(logs.stdout)
        raise
    finally:
        docker('rm', '-f', '-v', worker)
        kube('host', 'delete', f'node/{worker}', '--ignore-not-found', '--wait=false')


def run():
    original = review.registered_workers(tenants, worker_count=3)
    if os.environ.get('MISOKUBE_KUBE_PROXY_MODE') == 'none' and not review.BPF_SERVICES:
        raise RuntimeError('expected a proxy-free NodeAgent DaemonSet')
    for tenant in tenants:
        check_assignment(tenant, original)
    expected = {}
    created = []
    failures = []
    try:
        with disposable_worker(joined, original[0]):
            for tenant in tenants:
                kube(tenant, 'create', 'namespace', review.NS)
                created.append((tenant, review.NS))
                expected[tenant] = scale.create_fixtures(tenant, original, 1)
            baseline = scale.wait_for_inventory(tenants, original, expected, {})
            measure_stage('baseline', baseline, failures)
            lost, previous = lifecycle(original, expected, baseline, created, failures)
        if review.BPF_SERVICES and args.mode == 'abrupt' and not failures:
            replace_worker(original, expected, failures, lost, previous)
        if failures:
            raise RuntimeError(f"Worker lifecycle completed with traffic failures in {', '.join(failures)}")
    finally:
        for tenant, namespace in reversed(created):
            kube(tenant, 'delete', 'namespace', namespace, '--ignore-not-found', '--wait=false')
        for tenant in tenants:
            item = host_json('get', 'tenant', tenant)
            if item['spec']['zones'] != len(original):
                kube('host', 'patch', 'tenant', tenant, '--type=merge', '-p', json.dumps({'spec': {'zones': len(original)}}))


def missing_kernel_config(output):
    # Some hosted kernels expose neither /boot/config-* nor /proc/config.gz.
    # Only retry this particular failure on the disposable kind worker.
    errors = re.findall(r'\[ERROR [^\n]+', output)
    return (len(errors) == 1
            and errors[0].startswith('[ERROR SystemVerification]: failed to parse kernel config:')
            and 'unable to load kernel module: "configs"' in errors[0]
            and 'Module configs not found in directory /lib/modules/' in output)


def join_worker(worker=joined):
    command = shlex.split(docker('exec', control_plane, 'kubeadm', 'token', 'create', '--ttl=5m', '--print-join-command'))
    token = command[command.index('--token') + 1]
    log = artifacts / ('kubeadm-join.log' if worker == joined else 'replacement-join.log')

    def record(result):
        # TimeoutExpired can carry bytes even when subprocess.run uses text mode.
        def decode(value):
            return value.decode(errors='replace') if isinstance(value, bytes) else (value or '')
        output = (decode(result.stdout) + decode(result.stderr)).replace(token, '[redacted]')
        with log.open('a') as stream:
            stream.write(output)
        return output

    def attempt(*options):
        return subprocess.run(['docker', 'exec', '-i', worker, '/bin/sh', '-es'], text=True, capture_output=True,
                              input=shlex.join(command + ['--node-name', worker, *options]) + '\n', timeout=200)

    try:
        proc = attempt()
        output = record(proc)
        if proc.returncode and missing_kernel_config(output):
            print('kind worker kernel config unavailable. Retrying once without SystemVerification.', flush=True)
            proc = attempt('--ignore-preflight-errors=SystemVerification')
            record(proc)
        if proc.returncode:
            raise RuntimeError(f'kubeadm join failed, see {log}')
    except subprocess.TimeoutExpired as error:
        record(error)
        raise RuntimeError(f'kubeadm join timed out after {error.timeout}s, see {log}') from None
    finally:
        docker('exec', control_plane, 'kubeadm', 'token', 'delete', token.split('.')[0])

    # TLS bootstrap can finish before the kubelet publishes its Node. A
    # condition wait by name fails immediately when the object is absent.
    kube('host', 'wait', '--for=create', f'node/{worker}', '--timeout=90s', timeout=95)
    kube('host', 'wait', '--for=condition=Ready', f'node/{worker}', '--timeout=120s', timeout=125)
    kube('host', '-n', review.PLATFORM_NAMESPACE, 'wait', '--for=condition=Ready', 'pod', '-l', 'app=daemon',
         '--field-selector', f'spec.nodeName={worker}', '--timeout=120s', timeout=125)
    review.wait_for('CNI socket', lambda: docker('exec', worker, 'sh', '-ec', 'test -x /opt/cni/bin/tenantcni && test -s /etc/cni/net.d/10-tenantcni.conf && test -S /var/run/misokube/misokube.sock && echo ready'))
    review.wait_for('joined worker policy heartbeat', lambda:
                    host_json('get', 'node', worker)['metadata']['labels'].get('misokube.com/policy-ready') == 'true')


def add_worker(worker, stage, original, expected, failures, lost=None):
    join_worker(worker)
    new_node = host_json('get', 'node', worker)
    cidr = new_node['spec']['podCIDR']
    address = next(item['address'] for item in new_node['status']['addresses'] if item['type'] == 'InternalIP')
    identity = {'node': worker, 'uid': new_node['metadata']['uid'], 'podCIDR': cidr, 'internalIP': address}
    if lost and (lost['node'] == worker or lost['uid'] == identity['uid']):
        raise RuntimeError('replacement must have a fresh node name and UID')
    save(f'{stage}-node', identity)
    save(f'{stage}-peers', review.wait_for('peer routes and FDB after join', lambda: peers([control_plane, *original], cidr, address, True)))
    workers = [*original, worker]
    save(f'{stage}-assignments', set_zones(workers))

    for tenant in tenants:
        name = 'backend-3-0'
        backend = scale.backend_pod(name, worker, fanout=True)
        review.apply(tenant, [review.pod('client-3', worker), backend, review.service(name, name)])
        expected[tenant][scale.FANOUT].append(name)
        expected[tenant][name] = [name]
    added = scale.wait_for_inventory(tenants, workers, expected, {})
    for item in added.values():
        for name in ('client-3', 'backend-3-0'):
            if ipaddress.ip_address(item['pods'][name]['ip']) not in ipaddress.ip_network(cidr):
                raise RuntimeError(f'{name} did not receive an IP from the joined worker Pod CIDR')
    measure_stage(stage, added, failures)
    if review.BPF_SERVICES:
        check_native_worker(added, worker, stage)
    elif os.environ.get('MISOKUBE_KUBE_PROXY_MODE') == 'nftables':
        # Include the newly joined node while it has active Service traffic.
        checker = Path(__file__).with_name('kind-nftables.py')
        hooks = review.command(('python3', checker, '--name', cluster), timeout=90)
        (artifacts / 'joined-nftables.log').write_text(hooks + '\n')

    return identity, added


def remove_fixtures(added, expected):
    retired = {}
    for tenant in tenants:
        if review.BPF_SERVICES:
            retired[tenant] = {'name': 'backend-3-0', 'vip': added[tenant]['services']['backend-3-0']['vip']}
        kube(tenant, '-n', review.NS, 'delete', 'pod', 'client-3', 'backend-3-0')
        kube(tenant, '-n', review.NS, 'delete', 'service', 'backend-3-0')
        del expected[tenant]['backend-3-0']
        expected[tenant][scale.FANOUT].remove('backend-3-0')
    return retired


def replace_worker(original, expected, failures, lost, previous):
    worker = f'{cluster}-replacement-{test_id}'
    with disposable_worker(worker, original[0]):
        node, added = add_worker(worker, 'replacement', original, expected, failures, lost)
        for tenant in tenants:
            for kind, name in (('pods', 'client-3'), ('pods', 'backend-3-0'), ('services', 'backend-3-0')):
                if added[tenant][kind][name]['uid'] == previous[tenant][kind][name]['uid']:
                    raise RuntimeError(f'{tenant}/{name} was not recreated on the replacement worker')
        retired = remove_fixtures(added, expected)
        kube('host', 'drain', worker, '--ignore-daemonsets', '--delete-emptydir-data', '--timeout=150s', timeout=155)
    save('final-peers', review.wait_for('replacement routes and FDB removed',
        lambda: peers([control_plane, *original], node['podCIDR'], node['internalIP'], False)))
    save('final-assignments', set_zones(original))
    scale.wait_for_inventory(tenants, original, expected, retired)


def lifecycle(original, expected, baseline, created, failures):
    node, added = add_worker(joined, 'joined', original, expected, failures)
    cidr, address = node['podCIDR'], node['internalIP']
    moving_tenant = tenants[0]
    move_ns = f'{review.NS}-move'
    kube(moving_tenant, 'create', 'namespace', move_ns)
    created.append((moving_tenant, move_ns))
    kube(moving_tenant, '-n', move_ns, 'create', 'serviceaccount', 'probe')
    move_labels = {'app': 'moving'}
    template = review.pod('moving', joined, echo=True)
    template['spec'].pop('nodeSelector')
    template['spec']['affinity'] = {'nodeAffinity': {'preferredDuringSchedulingIgnoredDuringExecution': [
        {'weight': 100, 'preference': {'matchExpressions': [{'key': 'kubernetes.io/hostname', 'operator': 'In', 'values': [joined]}]}}
    ]}}
    moving = {'apiVersion': 'apps/v1', 'kind': 'Deployment', 'metadata': {'name': 'moving', 'namespace': move_ns},
              'spec': {'replicas': 1, 'selector': {'matchLabels': move_labels},
                       'template': {'metadata': {'labels': move_labels}, 'spec': template['spec']}}}
    service = review.service('moving', 'moving')
    service['metadata']['namespace'] = move_ns
    review.apply(moving_tenant, [moving, service])

    def moving_endpoint(previous_uid=None):
        host_svc = review.find_host(moving_tenant, 'services', 'moving', move_ns)
        host_name = host_svc['metadata']['name']
        slices = review.objects('host', 'endpointslices', review.host_ns(moving_tenant), '-l', f'kubernetes.io/service-name={host_name}')
        endpoints = [entry for item in slices for entry in (item.get('endpoints') or []) if entry['conditions'].get('ready')]
        if len(endpoints) != 1:
            return None
        target = endpoints[0]
        uid = target['targetRef']['uid']
        if previous_uid is None and target['nodeName'] != joined:
            raise LookupError(f'moving workload scheduled to {target["nodeName"]}, expected {joined}')
        if previous_uid is not None and (uid == previous_uid or target['nodeName'] not in original):
            return None
        return {'podUID': uid, 'worker': target['nodeName'], 'address': target['addresses'][0], 'vip': host_svc['spec']['clusterIP'], 'serviceUID': host_svc['metadata']['uid']}

    def check_moving(endpoint, value):
        vip = endpoint['vip']
        client = baseline[moving_tenant]['pods']['client-0']
        for protocol in ('TCP', 'UDP'):
            actual = kube('host', '-n', review.host_ns(moving_tenant), 'exec', client['host_name'], '--',
                          'python', '-c', review.fixture.CLIENT, protocol, vip, '8080', value, '3')
            if actual != f'{vip}:8080 {value}':
                raise LookupError(f'{protocol} Service probe returned {actual}')
        if review.BPF_SERVICES:
            endpoint['generation'] = moving_generation(client, endpoint)
        return 'TCP and UDP echoed'

    before = review.wait_for('Deployment Service endpoint on added worker', moving_endpoint, timeout=160)
    print(review.wait_for('Service before drain', lambda: check_moving(before, 'moving-before')), flush=True)
    retired = remove_fixtures(added, expected)
    if args.mode == "graceful":
        drained = kube('host', 'drain', joined, '--ignore-daemonsets', '--delete-emptydir-data', '--timeout=150s', timeout=155)
        (artifacts / 'drain.log').write_text(drained + '\n')
        after = review.wait_for('Deployment rescheduled after eviction', lambda: moving_endpoint(before['podUID']), timeout=160)
        docker('stop', '-t', '12', joined)
    else:
        docker('stop', '-t', '0', joined)
        kube('host', 'wait', '--for=condition=Ready=Unknown', f'node/{joined}', '--timeout=110s', timeout=115)
        save('unreachable-node', host_json('get', 'node', joined)['status']['conditions'])
    kube('host', 'delete', f'node/{joined}', '--timeout=45s', timeout=50)
    save('removed-peers', review.wait_for('peer routes and FDB after removal', lambda: peers([control_plane, *original], cidr, address, False)))
    save('removed-assignments', {
        tenant: review.wait_for(f'{tenant} observes removed capacity',
                                lambda: check_assignment(tenant, original, False), timeout=120)
        for tenant in tenants
    })
    save('restored-assignments', set_zones(original))
    if args.mode == "abrupt":
        after = review.wait_for('Deployment recovered after fencing and deleting the lost node',
                                lambda: moving_endpoint(before['podUID']), timeout=180)
    if after['vip'] != before['vip'] or after['serviceUID'] != before['serviceUID']:
        raise RuntimeError('the Service identity changed while its backend moved')
    print(review.wait_for('Service after worker removal', lambda: check_moving(after, 'moving-after')), flush=True)
    save('service-reschedule', {'before': before, 'after': after})

    recovered = scale.wait_for_inventory(tenants, original, expected, retired)
    for tenant in tenants:
        if recovered[tenant] != baseline[tenant]:
            raise RuntimeError(f'{tenant} surviving fixtures changed')
    measure_stage('removed', recovered, failures, retired)
    return node, added


if __name__ == "__main__":
    run()
    print('Worker lifecycle checks complete', flush=True)
