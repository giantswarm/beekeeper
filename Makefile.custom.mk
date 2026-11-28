.PHONY: install-cosign-retry
install-cosign-retry: ## Retry Rekor's conflict lookup race in the later steps of this CircleCI job.
	bash .circleci/install-cosign-retry.sh

# The generated go-build job runs make test before it signs the binaries, and
# align owns that job: this is where the repository can reach its later steps.
ifeq ($(CIRCLE_JOB),go-build)
test: install-cosign-retry
endif
