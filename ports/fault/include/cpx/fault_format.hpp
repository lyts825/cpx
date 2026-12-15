#pragma once

#include <cpx/fault_error.hpp>
#include <string>

namespace cpx::fault {

namespace detail {
// Native exception messages can contain bytes in the system code page.
// Preserve valid UTF-8 and escape malformed sequences before rendering JSON.
inline std::size_t utf8_width(std::string_view text) noexcept {
    const auto first = static_cast<unsigned char>(text.front());
    if (first < 0x80) return 1;
    if (first < 0xc2 || first > 0xf4) return 0;
    const std::size_t n = first < 0xe0 ? 2 : first < 0xf0 ? 3 : 4;
    if (text.size() < n) return 0;
    for (std::size_t i = 1; i < n; ++i)
        if ((static_cast<unsigned char>(text[i]) & 0xc0) != 0x80) return 0;
    const auto second = static_cast<unsigned char>(text[1]);
    if ((first == 0xe0 && second < 0xa0) || (first == 0xed && second >= 0xa0) ||
        (first == 0xf0 && second < 0x90) || (first == 0xf4 && second >= 0x90)) return 0;
    return n;
}

inline void append_text(std::string& out, std::string_view text) {
    constexpr char digits[] = "0123456789abcdef";
    while (!text.empty()) {
        const auto c = static_cast<unsigned char>(text.front());
        const auto width = utf8_width(text);
        if (c < 32 || c == 127 || !width) {
            out += "\\x";
            out += digits[c >> 4];
            out += digits[c & 15];
            text.remove_prefix(1);
        } else {
            if (c == '\\') out += '\\';
            out.append(text.data(), width);
            text.remove_prefix(width);
        }
    }
}

inline void append_code(std::string& out, std::string_view name, std::int64_t code, std::int32_t native) {
    append_text(out, name);
    out += ':' + std::to_string(code);
    if (native) out += " (native=" + std::to_string(native) + ')';
}
} // namespace detail

// Formatting is explicitly requested at the reporting boundary. Propagation
// itself neither constructs strings nor writes to any output stream.
template<class... E>
std::string describe(const failure<E...>& error) {
    std::string text;
    detail::append_code(text, error.domain_name(), error.code(), error.native());
    error.for_each([&](entry row) {
        text += '\n';
        text.append(2 * (row.depth + (row.type != kind::cause)), ' ');
        switch (row.type) {
        case kind::cause:
            text += "caused by ";
            detail::append_code(text, row.key, row.code, row.native);
            break;
        case kind::location:
            text += "at ";
            detail::append_text(text, row.key);
            text += ':' + std::to_string(row.number);
            if (!row.text.empty()) {
                text += " in ";
                detail::append_text(text, row.text);
            }
            break;
        case kind::field:
            detail::append_text(text, row.key);
            text += '=';
            [[fallthrough]];
        case kind::context:
            detail::append_text(text, row.text);
            break;
        }
    });
    if (error.truncated()) text += "\n  [truncated]";
    return text;
}

} // namespace cpx::fault
