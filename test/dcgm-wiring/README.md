# DCGM diagnostic wiring

`kubeneuron-test-dcgmi` is our own test double of NVIDIA's dcgmi client, not NVIDIA software: it talks to no DCGM host engine, tests no GPU, and records how the agent called it.
Run `make test-dcgm-wiring-kind` with Docker, kind, kubectl, Go, jq, curl and openssl.
`hack/kind-dcgm-wiring.sh` installs with `--policy-pack bare-metal-alpha` and `executionMode: Enabled`, puts the double and the synthetic `nvidia-smi` of `test/replacement/smi` in the worker's `spec.agent.hostTooling.binDir`, and points `dcgmiPath` at the double.
It checks that the agent attests the double, that the worker's report gives the GPU's persistence mode as the double's `dmon` gives it (on, off or none) and its readiness has the persistence mode hint only for off, that `kubeneuronctl health-check --profile Quick` and an approved RunDiag step both run it as `diag --host <dcgmEndpoint> -r 1` and pass, that a failed diagnostic escalates to the playbook's `onFailure`, that a removed client is refused with `no_dcgm_client` and handed to an operator without escalation, that a Quick health check is blocked once `dcgmiPath` is removed, and that an uninstall with `--delete-data` leaves no file in `/var/lib/kube-neuron` on the worker.
This checks the wiring, not DCGM: the diagnostic has not run on a live cluster.
