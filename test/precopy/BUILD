load("//tools:defs.bzl", "cc_binary")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

cc_binary(
    name = "workload",
    testonly = True,
    srcs = ["workload.cc"],
    copts = ["-O3"],
    linkstatic = True,
    deps = ["//test/util:io_uring_util"],
)
