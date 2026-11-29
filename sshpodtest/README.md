# SSH pod load test

This is a cluster-side investigation harness for ECOPROJECT-5631. It creates
the pinned `ssh-helper` pod from the same pod definition used by Virtbench and
three SSH targets in separate namespaces.

The scripts require `kubectl`, an accessible cluster, and permission to create
namespaces, pods, and read pod metrics/events. The target image is the local
UBI-based `quay.io/virtarraycert/ci_tools:sshpodtest-target-v2`. Build and push it
with `./build-target-image.sh`; the cluster can then pull it directly.

```sh
./deploy.sh
./monitor.sh 600       # monitor for 10 minutes
./load.sh 30 10 30        # duration seconds, events/sec, max concurrent events
./cleanup.sh
```

Example registry flow:

```sh
./build-target-image.sh
./deploy.sh
```

`load.sh` keeps one exec session open and launches one event at the requested
rate. Each event asynchronously issues one ICMP ping and one SSH command to
each target on port 2222. `MAX_CONCURRENT_EVENTS` bounds in-flight events so
background SSH processes cannot grow without limit; the script drains those
bounded events before exiting.
All command output is tee'd into timestamped files under `logs/`, including
helper pod logs, resource samples, events, pod descriptions, deployment output,
load results, and image-build output. The directory is ignored by Git.

The target password defaults to `sshpodtest-password`. If changing it, pass
the same value to both `build-target-image.sh` and `deploy.sh`; this is a
disposable test credential, not a production secret.
