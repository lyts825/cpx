// /// cpx
// dependencies = ["cpx/project", "cpx/diag"]
// ///
#include <cpx/diag.hpp>
#include <cpx/project.hpp>
#include <cstdio>

int main(int argc, char** argv) {
    auto project = cpx::project::open(".");
    if (!project) return cpx::diag::error("OPEN_FAILED").message(project.info().err).exit(1);
    auto lock = project.lock_check();
    if (!lock) return cpx::diag::error("LOCK_FAILED").message(lock.err).exit(1);
    const std::string environment = argc > 1 ? argv[1] : "ci";
    auto bundle = project.bundle(environment, "settings");
    if (!bundle) return cpx::diag::error("BUNDLE_FAILED").message(bundle.err).exit(1);
    for (auto& product : bundle.data["products"])
        std::puts(product.value("path", "").c_str());
}
