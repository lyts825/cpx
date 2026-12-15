#pragma once

#include <cpx/result.hpp>
#include <cstdint>
#include <string>
#include <string_view>

namespace cpx::codec {

enum class alphabet { standard, url };

namespace detail {

constexpr int digit(char c) noexcept {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

constexpr int byte(char high, char low) noexcept {
    int a = digit(high), b = digit(low);
    return a < 0 || b < 0 ? -1 : a * 16 + b;
}

constexpr int sextet(char c, alphabet a) noexcept {
    if (c >= 'A' && c <= 'Z') return c - 'A';
    if (c >= 'a' && c <= 'z') return c - 'a' + 26;
    if (c >= '0' && c <= '9') return c - '0' + 52;
    if (c == (a == alphabet::url ? '-' : '+')) return 62;
    if (c == (a == alphabet::url ? '_' : '/')) return 63;
    return -1;
}

} // namespace detail

inline std::string hex_encode(std::string_view bytes) {
    constexpr char digits[] = "0123456789abcdef";
    std::string out;
    out.reserve(bytes.size() * 2);
    for (unsigned char c : bytes) {
        out.push_back(digits[c >> 4]);
        out.push_back(digits[c & 15]);
    }
    return out;
}

inline result<std::string> hex_decode(std::string_view src, std::size_t limit = std::string_view::npos) {
    if (src.size() % 2) return errc::invalid_data;
    if (src.size() / 2 > limit) return errc::too_large;
    std::string out;
    out.reserve(src.size() / 2);
    for (std::size_t i = 0; i < src.size(); i += 2) {
        int value = detail::byte(src[i], src[i + 1]);
        if (value < 0) return errc::invalid_data;
        out.push_back(static_cast<char>(value));
    }
    return out;
}

// Encode one URL component. A literal '+' is not a space.
inline std::string percent_encode(std::string_view bytes) {
    constexpr char digits[] = "0123456789ABCDEF";
    std::string out;
    out.reserve(bytes.size());
    for (unsigned char c : bytes) {
        if ((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
            c == '-' || c == '.' || c == '_' || c == '~') {
            out.push_back(static_cast<char>(c));
        } else {
            out.push_back('%');
            out.push_back(digits[c >> 4]);
            out.push_back(digits[c & 15]);
        }
    }
    return out;
}

inline result<std::string> percent_decode(std::string_view src, std::size_t limit = std::string_view::npos) {
    std::string out;
    out.reserve(src.size() < limit ? src.size() : limit);
    for (std::size_t i = 0; i < src.size(); ++i) {
        if (out.size() == limit) return errc::too_large;
        if (src[i] != '%') {
            out.push_back(src[i]);
        } else {
            if (src.size() - i < 3) return errc::invalid_data;
            int value = detail::byte(src[i + 1], src[i + 2]);
            if (value < 0) return errc::invalid_data;
            out.push_back(static_cast<char>(value));
            i += 2;
        }
    }
    return out;
}

inline std::string base64_encode(std::string_view bytes, alphabet a = alphabet::standard) {
    const char* symbols = a == alphabet::url
        ? "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
        : "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    std::string out;
    out.reserve((bytes.size() / 3) * 4 + 4);
    std::uint32_t buffer = 0;
    unsigned bits = 0;
    for (unsigned char c : bytes) {
        buffer = (buffer << 8) | c;
        bits += 8;
        while (bits >= 6) {
            bits -= 6;
            out.push_back(symbols[(buffer >> bits) & 63]);
        }
    }
    if (bits) out.push_back(symbols[(buffer << (6 - bits)) & 63]);
    if (a == alphabet::standard)
        while (out.size() % 4) out.push_back('=');
    return out;
}

// Require canonical padding for standard Base64 and no padding for Base64url.
inline result<std::string> base64_decode(std::string_view src, alphabet a = alphabet::standard,
                                         std::size_t limit = std::string_view::npos) {
    if (a == alphabet::standard) {
        if (src.size() % 4) return errc::invalid_data;
        for (int i = 0; i < 2 && !src.empty() && src.back() == '='; ++i) src.remove_suffix(1);
    }
    if (src.size() % 4 == 1) return errc::invalid_data;
    const auto size = (src.size() / 4) * 3 + (src.size() % 4) * 3 / 4;
    if (size > limit) return errc::too_large;
    std::string out;
    out.reserve(size);
    std::uint32_t buffer = 0;
    unsigned bits = 0;
    for (char c : src) {
        int n = detail::sextet(c, a);
        if (n < 0) return errc::invalid_data;
        buffer = (buffer << 6) | static_cast<unsigned>(n);
        bits += 6;
        if (bits >= 8) {
            bits -= 8;
            out.push_back(static_cast<char>((buffer >> bits) & 255));
        }
    }
    if (buffer & ((1u << bits) - 1)) return errc::invalid_data;
    return out;
}

} // namespace cpx::codec
