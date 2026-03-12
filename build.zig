const std = @import("std");

pub fn build(b: *std.Build) void {
    const target = b.standardTargetOptions(.{});
    const optimize = b.standardOptimizeOption(.{});

    // --- Library module ---
    const talon_mod = b.addModule("talon", .{
        .root_source_file = b.path("src/talon.zig"),
        .target = target,
        .optimize = optimize,
    });

    // --- Static library ---
    const lib = b.addLibrary(.{
        .name = "talon",
        .root_module = talon_mod,
    });
    b.installArtifact(lib);

    // --- Unit tests ---
    const test_mod = b.createModule(.{
        .root_source_file = b.path("src/talon.zig"),
        .target = target,
        .optimize = optimize,
    });
    const tests = b.addTest(.{
        .root_module = test_mod,
    });
    const run_tests = b.addRunArtifact(tests);
    const test_step = b.step("test", "Run unit tests");
    test_step.dependOn(&run_tests.step);

    // --- Simulator ---
    const sim_mod = b.createModule(.{
        .root_source_file = b.path("src/sim.zig"),
        .target = target,
        .optimize = optimize,
    });
    sim_mod.addImport("talon", talon_mod);
    sim_mod.linkSystemLibrary("c", .{}); // TigerStyle: c_allocator needs libc
    const sim = b.addExecutable(.{
        .name = "sim",
        .root_module = sim_mod,
    });
    b.installArtifact(sim);

    const run_sim = b.addRunArtifact(sim);
    if (b.args) |args| run_sim.addArgs(args);
    const sim_step = b.step("sim", "Run the simulator");
    sim_step.dependOn(&run_sim.step);

    // --- Benchmarks (always ReleaseFast) ---
    const bench_mod = b.createModule(.{
        .root_source_file = b.path("src/bench.zig"),
        .target = target,
        .optimize = .ReleaseFast,
    });
    bench_mod.addImport("talon", talon_mod);
    bench_mod.linkSystemLibrary("c", .{}); // TigerStyle: c_allocator needs libc
    const bench = b.addExecutable(.{
        .name = "bench",
        .root_module = bench_mod,
    });
    b.installArtifact(bench);

    const run_bench = b.addRunArtifact(bench);
    if (b.args) |args| run_bench.addArgs(args);
    const bench_step = b.step("bench", "Run benchmarks");
    bench_step.dependOn(&run_bench.step);
}
