#pragma once

#include <cpx/gen.h>
#include <cpx/result.hpp>
#include <string>
#include <string_view>

namespace cpx::gen {

namespace detail {
inline error failure(int code) {
    if (code == EINVAL) return {errc::invalid_argument, code};
    if (code == ENOENT) return {errc::not_found, code};
    if (code == EACCES || code == EPERM || code == EROFS) return {errc::permission_denied, code};
    return {errc::io_error, code};
}
} // namespace detail

class output_file {
    cpx_gen_context ctx_;
    std::string name_;
public:
    output_file(cpx_gen_context ctx, std::string_view name) : ctx_(ctx), name_(name) {}
    result<void> write(const void* data, size_t size) const {
        if ((!data && size) || name_.find('\0') != std::string::npos) return errc::invalid_argument;
        FILE* f = cpx_gen_output(ctx_, name_.c_str());
        if (!f) return detail::failure(errno);
        const bool ok = !size || fwrite(data, 1, size, f) == size;
        const int code = errno;
        if (fclose(f) && ok) return detail::failure(errno);
        if (!ok) return detail::failure(code);
        return {};
    }
    result<void> write(std::string_view data) const { return write(data.data(), data.size()); }
};

class context {
    cpx_gen_context ctx_;
public:
    context(int argc, char** argv) : ctx_{argc, argv} {}
    result<std::string> input(const std::string& name, size_t limit = 16u << 20) const {
        if (name.find('\0') != std::string::npos) return errc::invalid_argument;
        FILE* f = cpx_gen_input(ctx_, name.c_str());
        if (!f) return detail::failure(errno);
        std::string data;
        char block[4096];
        while (size_t n = fread(block, 1, sizeof block, f)) {
            if (n > limit - data.size()) {
                fclose(f);
                return errc::too_large;
            }
            data.append(block, n);
        }
        const bool ok = !ferror(f);
        const int code = errno;
        if (fclose(f)) return detail::failure(errno);
        if (!ok) return detail::failure(code);
        return data;
    }
    output_file output(std::string_view name) const { return {ctx_, name}; }
};

} // namespace cpx::gen
