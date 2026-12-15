#pragma once

#include <cpx/result.hpp>
#include <utf8proc.h>
#include <cstdlib>
#include <limits>
#include <memory>
#include <string>
#include <string_view>
#include <vector>

namespace cpx::text {

namespace detail {

inline int next(std::string_view input, utf8proc_int32_t& cp) noexcept {
    return static_cast<int>(utf8proc_iterate(
        reinterpret_cast<const utf8proc_uint8_t*>(input.data()),
        static_cast<utf8proc_ssize_t>(input.size() < 4 ? input.size() : 4), &cp));
}

inline bool space(utf8proc_int32_t cp) noexcept {
    if ((cp >= 9 && cp <= 13) || cp == 0x85) return true;
    const auto category = utf8proc_category(cp);
    return category == UTF8PROC_CATEGORY_ZS || category == UTF8PROC_CATEGORY_ZL ||
           category == UTF8PROC_CATEGORY_ZP;
}

inline result<std::string> transform(std::string_view input, int flags) {
    if (input.empty()) return std::string{};
    if (input.size() > static_cast<std::size_t>((std::numeric_limits<utf8proc_ssize_t>::max)()))
        return errc::too_large;
    utf8proc_uint8_t* output = nullptr;
    const auto n = utf8proc_map(reinterpret_cast<const utf8proc_uint8_t*>(input.data()),
                                static_cast<utf8proc_ssize_t>(input.size()), &output,
                                static_cast<utf8proc_option_t>(flags));
    std::unique_ptr<utf8proc_uint8_t, decltype(&std::free)> owner(output, &std::free);
    if (n == UTF8PROC_ERROR_NOMEM || n == UTF8PROC_ERROR_OVERFLOW) return errc::too_large;
    if (n < 0) return errc::invalid_data;
    if (!n) return std::string{};
    return std::string(reinterpret_cast<const char*>(output), static_cast<std::size_t>(n));
}

} // namespace detail

inline bool valid(std::string_view input) noexcept {
    utf8proc_int32_t cp;
    while (!input.empty()) {
        const int n = detail::next(input, cp);
        if (n <= 0) return false;
        input.remove_prefix(static_cast<std::size_t>(n));
    }
    return true;
}

// Keep interior whitespace, including line breaks. All returned strings own their bytes.
inline result<std::string> trim(std::string_view input) {
    std::size_t start = input.size(), end = 0;
    for (std::size_t i = 0; i < input.size();) {
        utf8proc_int32_t cp;
        const int n = detail::next(input.substr(i), cp);
        if (n <= 0) return errc::invalid_data;
        if (!detail::space(cp)) {
            if (start == input.size()) start = i;
            end = i + n;
        }
        i += n;
    }
    if (!end) return std::string{};
    return std::string(input.substr(start, end - start));
}

// Strip one leading UTF-8 BOM and normalize CRLF and bare CR, including the last line.
inline result<std::string> clean(std::string_view input) {
    if (!valid(input)) return errc::invalid_data;
    if (input.substr(0, 3) == "\xef\xbb\xbf") input.remove_prefix(3);
    std::string out;
    out.reserve(input.size());
    for (std::size_t i = 0; i < input.size(); ++i) {
        if (input[i] == '\r') {
            out.push_back('\n');
            if (i + 1 < input.size() && input[i + 1] == '\n') ++i;
        } else out.push_back(input[i]);
    }
    return out;
}

inline result<std::string> nfc(std::string_view input) {
    return detail::transform(input, UTF8PROC_STABLE | UTF8PROC_COMPOSE);
}

// Comparison key for grouping user-entered labels. Keep the original for display.
inline result<std::string> key(std::string_view input) {
    auto folded = detail::transform(input, UTF8PROC_STABLE | UTF8PROC_COMPOSE | UTF8PROC_COMPAT |
                                           UTF8PROC_CASEFOLD | UTF8PROC_IGNORE);
    if (!folded) return folded.error();
    return trim(*folded);
}

inline result<std::vector<std::string>> split(std::string_view input, std::string_view separator,
                                              std::size_t max_parts = 100000) {
    if (separator.empty() || !valid(separator)) return errc::invalid_argument;
    if (!valid(input)) return errc::invalid_data;
    std::vector<std::string> parts;
    for (;;) {
        if (parts.size() == max_parts) return errc::too_large;
        const auto pos = input.find(separator);
        parts.emplace_back(input.substr(0, pos));
        if (pos == input.npos) break;
        input.remove_prefix(pos + separator.size());
    }
    return parts;
}

} // namespace cpx::text
