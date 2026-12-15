#pragma once

#include <cpx/app.h>
#include <string_view>

namespace cpx::app {

class dependency_info {
    const cpx_dependency* entry_;
public:
    explicit dependency_info(const cpx_dependency* entry) : entry_(entry) {}
    explicit operator bool() const noexcept { return entry_ != nullptr; }
    std::string_view version() const noexcept { return entry_ ? entry_->version : ""; }
    unsigned revision() const noexcept { return entry_ ? entry_->revision : 0; }
};

struct context {
    std::string_view name() const noexcept { return cpx_app_name(); }
    std::string_view version() const noexcept { return cpx_app_version(); }
    std::string_view target() const noexcept { return cpx_app_target(); }
    std::string_view profile() const noexcept { return cpx_app_profile(); }
    bool is_wasm() const noexcept { return cpx_app_is_wasm() != 0; }
    bool has_feature(std::string_view feature) const noexcept {
        for (auto p = cpx_app_features; *p; ++p)
            if (feature == *p) return true;
        return false;
    }
    dependency_info dependency(std::string_view name) const noexcept {
        for (auto p = cpx_app_dependencies; p->name; ++p)
            if (name == p->name) return dependency_info(p);
        return dependency_info(nullptr);
    }
};

inline context current() noexcept { return {}; }

} // namespace cpx::app
