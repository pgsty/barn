import json
import os
import select
import subprocess
import sys
import time


def reply(value):
    if port is None:
        print(json.dumps(value), flush=True)
    else:
        value["nonce"] = nonce
        data = (json.dumps(value) + "\n").encode()
        # Port data and HOST_OPEN arrive on different virtqueues. The first
        # write may race the connection event. Bound retries and drop replies
        # to a disconnected client, without replaying the request itself.
        for delay in (0, .001, .005, .02, .05):
            if delay:
                time.sleep(delay)
            try:
                return os.write(port, data) == len(data)
            except BlockingIOError:
                continue
            except BrokenPipeError:
                break
        return False


def realtime_ns():
    # EL8 ships Python 3.6. Float-second APIs retain sub-microsecond resolution
    # at current epochs, below the uncertainty of an SSH clock measurement.
    return int(time.time() * 1_000_000_000)


def monotonic_ns():
    return int(time.monotonic() * 1_000_000_000)


def ntp_status():
    result = {"synchronized": None, "service": "unknown", "source": ""}
    try:
        output = subprocess.run(
            ["timedatectl", "show", "-p", "NTPSynchronized", "-p", "NTP"],
            stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            universal_newlines=True, timeout=2,
        )
        fields = dict(line.split("=", 1) for line in output.stdout.splitlines() if "=" in line)
        if "NTPSynchronized" in fields:
            result["synchronized"] = fields["NTPSynchronized"] == "yes"
        if "NTP" in fields:
            result["service"] = "active" if fields["NTP"] == "yes" else "inactive"
    except (OSError, subprocess.TimeoutExpired):
        pass
    try:
        output = subprocess.run(
            ["chronyc", "-n", "tracking"], stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, universal_newlines=True, timeout=2,
        )
        if output.returncode == 0:
            fields = dict((key.strip(), value.strip()) for key, value in
                          (line.split(":", 1) for line in output.stdout.splitlines() if ":" in line))
            result["service"] = "chrony"
            result["source"] = fields.get("Reference ID", "")
            result["synchronized"] = fields.get("Leap status") == "Normal"
    except (OSError, subprocess.TimeoutExpired):
        pass
    return result


def hello(expected):
    try:
        with open("/var/lib/barn/ready.json", encoding="utf-8") as stream:
            marker = json.load(stream)
    except FileNotFoundError:
        raise ValueError("guest setup is not complete")
    if any(marker.get(key) != value for key, value in expected.items()):
        raise ValueError("guest identity does not match the applied node")
    if port is None:
        reply({"ready": True, "ntp": ntp_status()})
    else:
        return reply({"ready": True, "protocol": 1})


def exchange(request, samples):
    if request["op"] == "status":
        reply({"ntp": ntp_status()})
    elif request["op"] == "sample":
        monotonic = monotonic_ns()
        stamp = realtime_ns()
        if len(samples) >= 8:
            raise ValueError("too many clock samples")
        samples[monotonic] = stamp
        sample = {"unix_ns": stamp, "monotonic_ns": monotonic}
        if request.get("rtc"):
            try:
                with open("/sys/class/rtc/rtc0/since_epoch", encoding="ascii") as rtc:
                    sample["rtc_unix"] = int(rtc.read())
            except (OSError, ValueError):
                # Still correct system time if the virtual RTC is unavailable.
                pass
        reply(sample)
    elif request["op"] == "set":
        anchor = request["monotonic_ns"]
        if anchor not in samples:
            raise ValueError("clock sample is unknown")
        elapsed = monotonic_ns() - anchor
        if not 0 <= elapsed <= 5_000_000_000:
            raise ValueError("clock sample expired before adjustment")
        if abs(realtime_ns() - samples[anchor] - elapsed) > 100_000_000:
            raise ValueError("guest clock changed during measurement; retry")
        # Carry the sampled host epoch forward on the guest monotonic clock,
        # so time spent transporting this request cannot set a stale epoch.
        time.clock_settime(time.CLOCK_REALTIME, (request["unix_ns"] + elapsed) / 1_000_000_000)
        samples.clear()
        reply({"adjusted": True})
    else:
        raise ValueError("unknown clock operation")


def serve():
    global port, nonce
    port = os.open("/dev/virtio-ports/org.pgsty.barn.time", os.O_RDWR | os.O_NONBLOCK)
    # The character device reports a persistent HUP while the host is away.
    # Edge-triggered polling sleeps even with no client attached.
    poller = select.epoll()
    poller.register(port, select.EPOLLIN | select.EPOLLET)
    pending = b""
    samples = None
    while True:
        poller.poll()
        while True:
            try:
                chunk = os.read(port, 4096)
            except BlockingIOError:
                break
            if not chunk:
                pending, samples = b"", None
                break
            pending += chunk
            while b"\n" in pending:
                line, pending = pending.split(b"\n", 1)
                if not line:
                    samples = None
                    continue
                try:
                    request = json.loads(line.decode())
                    if request["op"] == "hello":
                        samples = None
                        nonce = request["nonce"]
                        if hello(request["expected"]):
                            samples = {}
                    elif samples is not None:
                        exchange(request, samples)
                except (ValueError, KeyError, TypeError, OverflowError, OSError) as error:
                    samples = None
                    reply({"error": str(error)})
            if len(pending) > 4096:
                pending, samples = b"", None


port, nonce = None, None
if sys.argv[1] == "--virtio":
    serve()
else:
    try:
        hello(json.loads(sys.argv[1]))
        samples = {}
        for line in sys.stdin:
            exchange(json.loads(line), samples)
    except Exception as error:
        reply({"error": str(error)})
        sys.exit(1)
