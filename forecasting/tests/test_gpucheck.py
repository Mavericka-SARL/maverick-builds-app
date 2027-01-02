"""The GPU check's rule for whether a GPU runs this torch's kernels (DEP-04):
the GPU image's torch has sm_75 to sm_120, so an L4 or an RTX 4000 Ada (8.9)
runs sm_86's and a V100 (7.0) none."""

from __future__ import annotations

from mvx_forecasting.gpucheck import runs_on

BUILT = ["sm_75", "sm_80", "sm_86", "sm_90", "sm_100", "sm_120"]


# Requirements: DEP-04
def test_a_gpu_runs_kernels_of_its_major_version_up_to_its_minor():
    for cap in [(7, 5), (8, 0), (8, 6), (8, 9), (9, 0), (10, 0), (10, 3), (12, 0), (12, 1)]:
        assert runs_on(*cap, BUILT), cap
    for cap in [(6, 1), (7, 0), (11, 0)]:
        assert not runs_on(*cap, BUILT), cap


def test_ptx_runs_on_a_gpu_of_its_capability_or_newer():
    assert runs_on(13, 0, ["sm_90", "compute_90"])
    assert not runs_on(8, 0, ["compute_90"])
    assert not runs_on(8, 0, [])
