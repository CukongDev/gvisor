load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "packetmmap",
    srcs = [
        "endpoint.go",
        "endpoint_state.go",
        "ring_buffer.go",
    ],
    importpath = "gvisor.dev/gvisor/pkg/sentry/socket/netstack/packetmmap",
    visibility = [
        "//visibility:public",
    ],
    deps = [
        "//pkg/abi/linux",
        "//pkg/atomicbitops",
        "//pkg/bitmap",
        "//pkg/buffer",
        "//pkg/context",
        "//pkg/errors/linuxerr",
        "//pkg/hostarch",
        "//pkg/safemem",
        "//pkg/sentry/memmap",
        "//pkg/sentry/pgalloc",
        "//pkg/sentry/socket",
        "//pkg/sentry/usage",
        "//pkg/sync",
        "//pkg/tcpip",
        "//pkg/tcpip/header",
        "//pkg/tcpip/stack",
        "//pkg/waiter",
    ],
)

go_test(
    name = "packetmmap_test",
    size = "small",
    srcs = ["ring_buffer_test.go"],
    embed = [":packetmmap"],
    deps = [
        "//pkg/hostarch",
        "//pkg/sentry/contexttest",
        "//pkg/tcpip",
        "//pkg/tcpip/stack",
        "//pkg/tcpip/transport/packet",
        "//pkg/waiter",
    ],
)
