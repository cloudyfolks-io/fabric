# The API server of the CRD tests.
ENVTEST_K8S_VERSION ?= 1.36.2

.PHONY: ut
ut:
	cd api && go test ./...
	for i in 1 2 3; do \
		assets=$$(go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.24 use -p path $(ENVTEST_K8S_VERSION)) && break; \
		sleep 10; \
	done; \
	test -n "$$assets" && \
	KUBEBUILDER_ASSETS="$$assets" go test -coverprofile=profile.cov $$(go list ./pkg/... | grep -vw '^github.com/cloudyfolks-io/fabric/pkg/client')
	go test github.com/ovn-kubernetes/libovsdb/client
	go test ./test/e2e/framework

.PHONY: ovs-sandbox
ovs-sandbox: clean-ovs-sandbox
	docker run -itd --name ut-ovs-sandbox \
		--privileged \
		-v /tmp:/tmp \
		$(BASE_IMAGE):$(RELEASE_TAG) ovs-sandbox -i

.PHONY: clean-ovs-sandbox
clean-ovs-sandbox:
	file /tmp/sandbox && docker rm -f ut-ovs-sandbox && rm -fr /tmp/sandbox

.PHONY: cp-ovs-ctl
cp-ovs-ctl:
	docker cp ut-ovs-sandbox:/usr/bin/ovs-vsctl /usr/bin/ovs-vsctl
	/usr/bin/ovs-vsctl --db=unix:/tmp/sandbox/db.sock show

.PHONY: cover
cover:
	go test ./pkg/ovs ./pkg/util ./pkg/ipam -gcflags=all=-l -coverprofile=cover.out -covermode=atomic
	go tool cover -func=cover.out | grep -v "100.0%"
	go tool cover -html=cover.out -o cover.html

.PHONY: ipam-bench
ipam-bench:
	go test -timeout 30m -bench='^BenchmarkIPAM' -benchtime=10000x -run='^$$' ./pkg/ipam -args -logtostderr=false
	go test -timeout 90m -bench='^BenchmarkParallelIPAM' -benchtime=10x -run='^$$' ./pkg/ipam -args -logtostderr=false
