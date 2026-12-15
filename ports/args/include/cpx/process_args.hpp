#pragma once

#include <cpx/args.hpp>

#ifdef _WIN32
#ifndef NOMINMAX
#define NOMINMAX
#endif
#include <windows.h>
#include <shellapi.h>
#include <memory>
#endif

namespace cpx::args {

// Call this at the program entry point. For a supplied or modified argument
// vector, use parse() instead. Narrow argv may already be lossy on Windows.
inline result<arguments> parse_main(int argc, const char* const* argv,
                                    std::initializer_list<option> specs, issue* problem = nullptr) {
#ifdef _WIN32
    (void)argc;
    (void)argv;
    int count = 0;
    auto release = [](wchar_t** p) { ::LocalFree(p); };
    std::unique_ptr<wchar_t*[], decltype(release)> wide(
        ::CommandLineToArgvW(::GetCommandLineW(), &count), release);
    if (!wide) {
        if (problem) *problem = {0, "Cannot read the process command line"};
        return errc::invalid_argument;
    }
    std::vector<std::string> utf8(count);
    std::vector<const char*> values(count);
    for (int i = 0; i < count; ++i) {
        auto convert = [&](char* dest, int capacity) {
            return ::WideCharToMultiByte(CP_UTF8, WC_ERR_INVALID_CHARS, wide[i], -1,
                                         dest, capacity, nullptr, nullptr);
        };
        const int bytes = convert(nullptr, 0);
        utf8[i].resize(bytes);
        if (!bytes || convert(utf8[i].data(), bytes) != bytes) {
            if (problem) *problem = {i, "Invalid Unicode argument"};
            return errc::invalid_data;
        }
        values[i] = utf8[i].c_str();
    }
    return parse(count, values.data(), specs, problem);
#else
    return parse(argc, argv, specs, problem);
#endif
}

} // namespace cpx::args
