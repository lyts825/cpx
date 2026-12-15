#pragma once

#include <cpx/result.hpp>
#include <cpx/text.hpp>
#include <string>
#include <string_view>
#include <vector>

namespace cpx::glob {

namespace detail {

// Treat names as portable relative paths. No filesystem access or normalization.
inline bool relative(std::string_view path) {
    if (path.empty() || path.size() > 4096 || path.find_first_of("\\:") != path.npos ||
        path.find('\0') != path.npos || !text::valid(path)) return false;
    while (true) {
        const auto slash = path.find('/');
        const auto part = path.substr(0, slash);
        if (part.empty() || part == "." || part == "..") return false;
        if (slash == path.npos) return true;
        path.remove_prefix(slash + 1);
    }
}

// The full path is already validated. Move past one UTF-8 code point.
inline std::size_t advance(std::string_view part, std::size_t i) noexcept {
    ++i;
    while (i < part.size() && (static_cast<unsigned char>(part[i]) & 0xc0) == 0x80) ++i;
    return i;
}

inline bool component(std::string_view mask, std::string_view name) noexcept {
    std::size_t i = 0, j = 0, star = mask.npos, retry = 0;
    while (j < name.size()) {
        if (i < mask.size() && mask[i] == '*') {
            star = i++;
            retry = j;
        } else if (i < mask.size() && mask[i] == '?') {
            ++i;
            j = advance(name, j);
        } else if (i < mask.size() && mask[i] == name[j]) {
            ++i;
            ++j;
        } else if (star != mask.npos) {
            i = star + 1;
            retry = advance(name, retry);
            j = retry;
        } else return false;
    }
    while (i < mask.size() && mask[i] == '*') ++i;
    return i == mask.size();
}

} // namespace detail

class pattern {
    std::vector<std::string> parts_;
    pattern() = default;
    friend result<pattern> compile(std::string_view);

public:
    bool matches(std::string_view path) const {
        if (!detail::relative(path)) return false;
        std::size_t i = 0, start = 0, star = path.npos, retry = 0;
        auto next = [&](std::size_t pos) {
            const auto end = path.find('/', pos);
            return end == path.npos ? path.size() : end + 1;
        };
        // A whole "**" component consumes zero or more complete path components.
        while (start < path.size()) {
            if (i < parts_.size() && parts_[i] == "**") {
                star = i++;
                retry = start;
                continue;
            }
            const auto slash = path.find('/', start);
            if (i < parts_.size() && detail::component(parts_[i], path.substr(start, slash - start))) {
                ++i;
                start = slash == path.npos ? path.size() : slash + 1;
            } else if (star != path.npos) {
                i = star + 1;
                start = retry = next(retry);
            } else return false;
        }
        while (i < parts_.size() && parts_[i] == "**") ++i;
        return i == parts_.size();
    }

    std::vector<std::string> select(const std::vector<std::string>& names) const {
        std::vector<std::string> out;
        for (const auto& name : names)
            if (matches(name)) out.push_back(name);
        return out;
    }
};

inline result<pattern> compile(std::string_view mask) {
    if (mask.size() > 4096) return errc::too_large;
    if (!detail::relative(mask)) return errc::invalid_argument;
    pattern out;
    while (true) {
        const auto slash = mask.find('/');
        const auto part = mask.substr(0, slash);
        if (part != "**" && part.find("**") != part.npos) return errc::invalid_argument;
        out.parts_.emplace_back(part);
        if (slash == mask.npos) break;
        mask.remove_prefix(slash + 1);
    }
    return out;
}

} // namespace cpx::glob
