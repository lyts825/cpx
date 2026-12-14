#include <cpx/diag.hpp>
#include <cpx/gen.hpp>

int main(int argc, char** argv) {
    cpx::gen::context gen(argc, argv);
    auto version = gen.input("data/version.txt", 128);
    if (!version) return cpx::diag::error("INPUT_FAILED").message("Cannot read data/version.txt.").exit(1);

    while (!version->empty() && (version->back() == '\n' || version->back() == '\r')) version->pop_back();
    constexpr auto allowed = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ.+-";
    if (version->empty() || version->find_first_not_of(allowed) != std::string::npos)
        return cpx::diag::error("INVALID_VERSION").message("Invalid version string.").exit(2);

    auto written = gen.output("generated/version.h").write("#pragma once\n#define APP_VERSION \"" + *version + "\"\n");
    if (!written) return cpx::diag::error("OUTPUT_FAILED").message("Cannot write generated/version.h.").exit(3);
    return 0;
}
