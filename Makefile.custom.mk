.PHONY: install-cosign-retry
install-cosign-retry: ## Retry Rekor's conflict lookup race in the later steps of this CircleCI job.
	bash .circleci/install-cosign-retry.sh

# The generated go-build job runs make test before it signs the binaries, and
# align owns that job: this is where the repository can reach its later steps.
ifeq ($(CIRCLE_JOB),go-build)
test: install-cosign-retry
endif

CONTROLLER_GEN ?= go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0

.PHONY: generate
generate: ## Generate the API's deepcopy functions and CustomResourceDefinitions.
	$(CONTROLLER_GEN) object paths=./api/...
	go run golang.org/x/tools/cmd/goimports@v0.53.0 -local github.com/giantswarm/beekeeper -w api
	$(CONTROLLER_GEN) crd:allowDangerousTypes=true paths=./api/... output:crd:artifacts:config=config/crd
	cp config/crd/*.yaml helm/beekeeper/crds/

.PHONY: check-chart-crds
check-chart-crds:
	diff -ru config/crd helm/beekeeper/crds

test: check-chart-crds
