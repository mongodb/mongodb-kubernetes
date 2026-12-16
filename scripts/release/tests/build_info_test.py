from scripts.release.build.build_info import (
    BUILDER_PODMAN,
    BinaryInfo,
    BuildInfo,
    HelmChartInfo,
    ImageInfo,
    load_build_info,
)
from scripts.release.build.build_scenario import BuildScenario


# TODO: Target testdata (test build_info.json file) and not the production build_info.json file from codebase
def test_load_build_info_development():
    expected_build_info = BuildInfo(
        images={
            "operator": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-operator/Dockerfile",
            ),
            "operator-race": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-operator/Dockerfile",
            ),
            "init-database": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-init-database",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-init-database/Dockerfile",
            ),
            "mongodb-proxy": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-mongodb-proxy",
                platforms=["linux/arm64", "linux/amd64", "linux/s390x", "linux/ppc64le"],
                dockerfile_path="docker/mongodb-kubernetes-mongodb-proxy/Dockerfile",
            ),
            "mongodb-reporter": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-mongodb-reporter",
                platforms=["linux/arm64", "linux/amd64", "linux/s390x", "linux/ppc64le"],
                dockerfile_path="docker/mongodb-kubernetes-mongodb-reporter/Dockerfile",
            ),
            "init-ops-manager": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-init-ops-manager",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-init-ops-manager/Dockerfile",
            ),
            "database": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-database",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-database/Dockerfile",
            ),
            "mco-tests": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-community-tests",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-community-tests/Dockerfile",
            ),
            "meko-tests": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-tests",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-tests/Dockerfile",
            ),
            "meko-tests-ibm-power": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-tests",
                platforms=["linux/ppc64le"],
                dockerfile_path="docker/mongodb-kubernetes-tests/Dockerfile",
                builder=BUILDER_PODMAN,
                architecture_suffix=True,
            ),
            "meko-tests-ibm-z": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-tests",
                platforms=["linux/s390x"],
                dockerfile_path="docker/mongodb-kubernetes-tests/Dockerfile",
                builder=BUILDER_PODMAN,
                architecture_suffix=True,
            ),
            "meko-tests-arm64": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-tests",
                platforms=["linux/arm64"],
                dockerfile_path="docker/mongodb-kubernetes-tests/Dockerfile",
                architecture_suffix=True,
            ),
            "readiness-probe": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-readinessprobe",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-readinessprobe/Dockerfile",
            ),
            "upgrade-hook": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-operator-version-upgrade-post-start-hook",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-upgrade-hook/Dockerfile",
            ),
            "agent": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-agent",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-agent/Dockerfile",
                skip_if_exists=True,
            ),
            "ops-manager": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-enterprise-ops-manager-ubi",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-enterprise-ops-manager/Dockerfile",
                skip_if_exists=True,
            ),
        },
        binaries={
            "kubectl-mongodb": BinaryInfo(
                s3_store="mongodb-kubernetes-dev",
                platforms=["linux/amd64"],
            )
        },
        helm_charts={
            "mongodb-kubernetes": HelmChartInfo(
                version_prefix="0.0.0+",
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb/helm-charts",
            )
        },
    )

    build_info = load_build_info(BuildScenario.DEVELOPMENT)

    assert build_info == expected_build_info


def test_load_build_info_patch():
    expected_build_info = BuildInfo(
        images={
            "operator": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-operator/Dockerfile",
            ),
            "operator-race": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-operator/Dockerfile",
            ),
            "init-database": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-init-database",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-init-database/Dockerfile",
            ),
            "mongodb-proxy": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-mongodb-proxy",
                platforms=["linux/arm64", "linux/amd64", "linux/s390x", "linux/ppc64le"],
                dockerfile_path="docker/mongodb-kubernetes-mongodb-proxy/Dockerfile",
            ),
            "mongodb-reporter": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-mongodb-reporter",
                platforms=["linux/arm64", "linux/amd64", "linux/s390x", "linux/ppc64le"],
                dockerfile_path="docker/mongodb-kubernetes-mongodb-reporter/Dockerfile",
            ),
            "init-ops-manager": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-init-ops-manager",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-init-ops-manager/Dockerfile",
            ),
            "database": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-database",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-database/Dockerfile",
            ),
            "mco-tests": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-community-tests",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-community-tests/Dockerfile",
            ),
            "meko-tests": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-tests",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-tests/Dockerfile",
            ),
            "meko-tests-arm64": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-tests",
                platforms=["linux/arm64"],
                dockerfile_path="docker/mongodb-kubernetes-tests/Dockerfile",
                architecture_suffix=True,
            ),
            "meko-tests-ibm-power": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-tests",
                platforms=["linux/ppc64le"],
                dockerfile_path="docker/mongodb-kubernetes-tests/Dockerfile",
                builder=BUILDER_PODMAN,
                architecture_suffix=True,
            ),
            "meko-tests-ibm-z": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-tests",
                platforms=["linux/s390x"],
                dockerfile_path="docker/mongodb-kubernetes-tests/Dockerfile",
                builder=BUILDER_PODMAN,
                architecture_suffix=True,
            ),
            "readiness-probe": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-readinessprobe",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-readinessprobe/Dockerfile",
            ),
            "upgrade-hook": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-kubernetes-operator-version-upgrade-post-start-hook",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-upgrade-hook/Dockerfile",
            ),
            "agent": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-agent",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-agent/Dockerfile",
                skip_if_exists=True,
            ),
            "ops-manager": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb-enterprise-ops-manager-ubi",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-enterprise-ops-manager/Dockerfile",
                skip_if_exists=True,
            ),
        },
        binaries={
            "kubectl-mongodb": BinaryInfo(
                s3_store="mongodb-kubernetes-dev",
                platforms=["linux/amd64"],
            )
        },
        helm_charts={
            "mongodb-kubernetes": HelmChartInfo(
                version_prefix="0.0.0+",
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/dev/mongodb/helm-charts",
            )
        },
    )

    build_info = load_build_info(BuildScenario.PATCH)

    assert build_info == expected_build_info


def test_load_build_info_staging():
    expected_build_info = BuildInfo(
        images={
            "operator": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-kubernetes",
                secondary_repositories=["quay.io/mongodb/staging/mongodb-kubernetes"],
                platforms=["linux/arm64", "linux/amd64", "linux/s390x", "linux/ppc64le"],
                dockerfile_path="docker/mongodb-kubernetes-operator/Dockerfile",
                latest_tag=True,
                sign=True,
            ),
            "operator-race": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-kubernetes",
                secondary_repositories=["quay.io/mongodb/staging/mongodb-kubernetes"],
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-operator/Dockerfile",
                sign=True,
            ),
            "init-database": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-kubernetes-init-database",
                secondary_repositories=["quay.io/mongodb/staging/mongodb-kubernetes-init-database"],
                platforms=["linux/arm64", "linux/amd64", "linux/s390x", "linux/ppc64le"],
                dockerfile_path="docker/mongodb-kubernetes-init-database/Dockerfile",
                latest_tag=True,
                sign=True,
            ),
            "mongodb-proxy": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-kubernetes-mongodb-proxy",
                platforms=["linux/arm64", "linux/amd64", "linux/s390x", "linux/ppc64le"],
                dockerfile_path="docker/mongodb-kubernetes-mongodb-proxy/Dockerfile",
                latest_tag=True,
                sign=True,
            ),
            "mongodb-reporter": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-kubernetes-mongodb-reporter",
                platforms=["linux/arm64", "linux/amd64", "linux/s390x", "linux/ppc64le"],
                dockerfile_path="docker/mongodb-kubernetes-mongodb-reporter/Dockerfile",
                latest_tag=True,
                sign=True,
            ),
            "init-ops-manager": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-kubernetes-init-ops-manager",
                secondary_repositories=["quay.io/mongodb/staging/mongodb-kubernetes-init-ops-manager"],
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-init-ops-manager/Dockerfile",
                latest_tag=True,
                sign=True,
            ),
            "database": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-kubernetes-database",
                secondary_repositories=["quay.io/mongodb/staging/mongodb-kubernetes-database"],
                platforms=["linux/arm64", "linux/amd64", "linux/s390x", "linux/ppc64le"],
                dockerfile_path="docker/mongodb-kubernetes-database/Dockerfile",
                latest_tag=True,
                sign=True,
            ),
            "mco-tests": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-community-tests",
                secondary_repositories=["quay.io/mongodb/staging/mongodb-community-tests"],
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-community-tests/Dockerfile",
            ),
            "meko-tests": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-kubernetes-tests",
                secondary_repositories=["quay.io/mongodb/staging/mongodb-kubernetes-tests"],
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-tests/Dockerfile",
            ),
            "meko-tests-arm64": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-kubernetes-tests",
                secondary_repositories=["quay.io/mongodb/staging/mongodb-kubernetes-tests"],
                platforms=["linux/arm64"],
                dockerfile_path="docker/mongodb-kubernetes-tests/Dockerfile",
                architecture_suffix=True,
            ),
            "meko-tests-ibm-power": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-kubernetes-tests",
                secondary_repositories=["quay.io/mongodb/staging/mongodb-kubernetes-tests"],
                platforms=["linux/ppc64le"],
                dockerfile_path="docker/mongodb-kubernetes-tests/Dockerfile",
                builder=BUILDER_PODMAN,
                architecture_suffix=True,
            ),
            "meko-tests-ibm-z": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-kubernetes-tests",
                secondary_repositories=["quay.io/mongodb/staging/mongodb-kubernetes-tests"],
                platforms=["linux/s390x"],
                dockerfile_path="docker/mongodb-kubernetes-tests/Dockerfile",
                builder=BUILDER_PODMAN,
                architecture_suffix=True,
            ),
            "readiness-probe": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-kubernetes-readinessprobe",
                secondary_repositories=["quay.io/mongodb/staging/mongodb-kubernetes-readinessprobe"],
                platforms=["linux/arm64", "linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-readinessprobe/Dockerfile",
                latest_tag=True,
                sign=True,
            ),
            "upgrade-hook": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-kubernetes-operator-version-upgrade-post-start-hook",
                secondary_repositories=[
                    "quay.io/mongodb/staging/mongodb-kubernetes-operator-version-upgrade-post-start-hook"
                ],
                platforms=["linux/arm64", "linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-upgrade-hook/Dockerfile",
                latest_tag=True,
                sign=True,
            ),
            "agent": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-agent",
                secondary_repositories=["quay.io/mongodb/staging/mongodb-agent"],
                platforms=["linux/arm64", "linux/amd64", "linux/s390x", "linux/ppc64le"],
                dockerfile_path="docker/mongodb-agent/Dockerfile",
                sign=True,
                skip_if_exists=True,
            ),
            "ops-manager": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-enterprise-ops-manager-ubi",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-enterprise-ops-manager/Dockerfile",
                sign=True,
                skip_if_exists=True,
            ),
        },
        binaries={
            "kubectl-mongodb": BinaryInfo(
                s3_store="mongodb-kubernetes-staging",
                platforms=[
                    "darwin/amd64",
                    "darwin/arm64",
                    "linux/amd64",
                    "linux/arm64",
                    "linux/s390x",
                    "linux/ppc64le",
                ],
                sign=False,
            )
        },
        helm_charts={
            "mongodb-kubernetes": HelmChartInfo(
                sign=True,
                version_prefix="0.0.0+",
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb/helm-charts",
                secondary_repositories=["quay.io/mongodb/staging/helm-charts"],
            )
        },
    )

    build_info = load_build_info(BuildScenario.STAGING)

    assert build_info == expected_build_info


def test_load_build_info_release():
    expected_build_info = BuildInfo(
        images={
            "operator": ImageInfo(
                repository="quay.io/mongodb/mongodb-kubernetes",
                platforms=["linux/arm64", "linux/amd64", "linux/s390x", "linux/ppc64le"],
                dockerfile_path="docker/mongodb-kubernetes-operator/Dockerfile",
                skip_if_exists=True,
                olm_tag=True,
                sign=True,
            ),
            "init-database": ImageInfo(
                repository="quay.io/mongodb/mongodb-kubernetes-init-database",
                platforms=["linux/arm64", "linux/amd64", "linux/s390x", "linux/ppc64le"],
                dockerfile_path="docker/mongodb-kubernetes-init-database/Dockerfile",
                skip_if_exists=True,
                olm_tag=True,
                sign=True,
            ),
            "init-ops-manager": ImageInfo(
                repository="quay.io/mongodb/mongodb-kubernetes-init-ops-manager",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-init-ops-manager/Dockerfile",
                skip_if_exists=True,
                olm_tag=True,
                sign=True,
            ),
            "database": ImageInfo(
                repository="quay.io/mongodb/mongodb-kubernetes-database",
                platforms=["linux/arm64", "linux/amd64", "linux/s390x", "linux/ppc64le"],
                dockerfile_path="docker/mongodb-kubernetes-database/Dockerfile",
                skip_if_exists=True,
                olm_tag=True,
                sign=True,
            ),
            "meko-tests": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-kubernetes-tests",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-tests/Dockerfile",
            ),
            "meko-tests-arm64": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-kubernetes-tests",
                platforms=["linux/arm64"],
                dockerfile_path="docker/mongodb-kubernetes-tests/Dockerfile",
                architecture_suffix=True,
            ),
            "meko-tests-ibm-power": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-kubernetes-tests",
                platforms=["linux/ppc64le"],
                dockerfile_path="docker/mongodb-kubernetes-tests/Dockerfile",
                builder=BUILDER_PODMAN,
                architecture_suffix=True,
            ),
            "meko-tests-ibm-z": ImageInfo(
                repository="268558157000.dkr.ecr.us-east-1.amazonaws.com/staging/mongodb-kubernetes-tests",
                platforms=["linux/s390x"],
                dockerfile_path="docker/mongodb-kubernetes-tests/Dockerfile",
                builder=BUILDER_PODMAN,
                architecture_suffix=True,
            ),
            "readiness-probe": ImageInfo(
                repository="quay.io/mongodb/mongodb-kubernetes-readinessprobe",
                platforms=["linux/arm64", "linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-readinessprobe/Dockerfile",
                skip_if_exists=True,
                olm_tag=True,
                sign=True,
            ),
            "upgrade-hook": ImageInfo(
                repository="quay.io/mongodb/mongodb-kubernetes-operator-version-upgrade-post-start-hook",
                platforms=["linux/arm64", "linux/amd64"],
                dockerfile_path="docker/mongodb-kubernetes-upgrade-hook/Dockerfile",
                skip_if_exists=True,
                olm_tag=True,
                sign=True,
            ),
            "agent": ImageInfo(
                repository="quay.io/mongodb/mongodb-agent",
                secondary_repositories=["quay.io/mongodb/mongodb-agent-ubi"],
                platforms=["linux/arm64", "linux/amd64", "linux/s390x", "linux/ppc64le"],
                dockerfile_path="docker/mongodb-agent/Dockerfile",
                skip_if_exists=True,
                olm_tag=True,
                sign=True,
            ),
            "ops-manager": ImageInfo(
                repository="quay.io/mongodb/mongodb-enterprise-ops-manager-ubi",
                platforms=["linux/amd64"],
                dockerfile_path="docker/mongodb-enterprise-ops-manager/Dockerfile",
                skip_if_exists=True,
                olm_tag=True,
                sign=True,
            ),
        },
        binaries={
            "kubectl-mongodb": BinaryInfo(
                s3_store="mongodb-kubernetes-release",
                platforms=[
                    "darwin/amd64",
                    "darwin/arm64",
                    "linux/amd64",
                    "linux/arm64",
                    "linux/s390x",
                    "linux/ppc64le",
                ],
                sign=True,
            )
        },
        helm_charts={
            "mongodb-kubernetes": HelmChartInfo(
                sign=True,
                repository="quay.io/mongodb/helm-charts",
            )
        },
    )

    build_info = load_build_info(BuildScenario.RELEASE)

    assert build_info == expected_build_info
