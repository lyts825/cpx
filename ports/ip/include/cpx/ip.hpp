#pragma once

#include <cpx/result.hpp>
#include <algorithm>
#include <array>
#include <cstddef>
#include <cstdint>
#include <string>
#include <string_view>

namespace cpx::ip {

using ipv4 = std::array<std::uint8_t, 4>;
using ipv6 = std::array<std::uint8_t, 16>;

namespace detail {

inline bool decimal(std::string_view s, unsigned limit, unsigned& value) {
    if (s.empty() || (s.size() > 1 && s[0] == '0')) return false;
    value = 0;
    for (char c : s) {
        if (c < '0' || c > '9') return false;
        value = value * 10 + static_cast<unsigned>(c - '0');
        if (value > limit) return false;
    }
    return true;
}

inline bool dotted(std::string_view input, std::uint8_t* bytes) {
    for (int i = 0; i < 4; ++i) {
        auto end = input.find('.');
        unsigned octet;
        if ((end == input.npos) != (i == 3) || !decimal(input.substr(0, end), 255, octet))
            return false;
        bytes[i] = static_cast<std::uint8_t>(octet);
        if (i < 3) input.remove_prefix(end + 1);
    }
    return true;
}

inline std::string dotted_string(const std::uint8_t* bytes) {
    std::string out = std::to_string(bytes[0]);
    for (int i = 1; i < 4; ++i) {
        out += '.';
        out += std::to_string(bytes[i]);
    }
    return out;
}

// Parse a side of "::". An IPv4 literal can occupy the final two groups only.
inline bool groups(std::string_view part, bool last, ipv6& bytes, std::size_t& used) {
    if (part.empty()) return true;
    if (part.back() == ':') return false;
    while (!part.empty()) {
        const auto end = part.find(':');
        auto group = part.substr(0, end);
        if (last && end == part.npos && group.find('.') != group.npos) {
            if (used > 12 || !dotted(group, bytes.data() + used)) return false;
            used += 4;
            return true;
        }
        if (used >= 16 || group.empty() || group.size() > 4) return false;
        unsigned n = 0;
        for (char c : group) {
            n *= 16;
            if (c >= '0' && c <= '9') n += c - '0';
            else if (c >= 'a' && c <= 'f') n += c - 'a' + 10;
            else if (c >= 'A' && c <= 'F') n += c - 'A' + 10;
            else return false;
        }
        bytes[used++] = static_cast<std::uint8_t>(n >> 8);
        bytes[used++] = static_cast<std::uint8_t>(n);
        if (end == part.npos) break;
        part.remove_prefix(end + 1);
    }
    return true;
}

} // namespace detail

class address {
    ipv6 bytes_{};
    bool v6_;
public:
    explicit address(ipv4 bytes) noexcept : v6_(false) {
        std::copy(bytes.begin(), bytes.end(), bytes_.begin());
    }
    explicit address(ipv6 bytes) noexcept : bytes_(bytes), v6_(true) {}
    bool is_v4() const noexcept { return !v6_; }
    bool is_v6() const noexcept { return v6_; }
    std::size_t size() const noexcept { return v6_ ? 16 : 4; }
    const std::uint8_t* data() const noexcept { return bytes_.data(); }
    bool is_unspecified() const noexcept { return bytes_ == ipv6{}; }
    bool is_loopback() const noexcept {
        if (!v6_) return bytes_[0] == 127;
        ipv6 loop{};
        loop[15] = 1;
        return bytes_ == loop;
    }
    bool is_multicast() const noexcept {
        return v6_ ? bytes_[0] == 255 : (bytes_[0] & 0xf0) == 0xe0;
    }
    bool is_v4_mapped() const noexcept {
        return v6_ && bytes_[10] == 255 && bytes_[11] == 255 &&
               std::all_of(data(), data() + 10, [](std::uint8_t b) { return b == 0; });
    }

    std::string str() const {
        if (!v6_) return detail::dotted_string(data());
        if (is_v4_mapped()) return "::ffff:" + detail::dotted_string(data() + 12);
        // Compress the first longest run of at least two zero groups.
        std::size_t start = 8, count = 1, run = 0;
        for (std::size_t i = 0; i < 8; ++i) {
            run = (bytes_[2*i] || bytes_[2*i+1]) ? 0 : run + 1;
            if (run > count) { count = run; start = i + 1 - run; }
        }
        std::string out;
        for (std::size_t i = 0; i < 8;) {
            if (i == start) { out += "::"; i += count; continue; }
            if (!out.empty() && out.back() != ':') out += ':';
            unsigned n = (bytes_[2*i] << 8) | bytes_[2*i+1];
            for (int shift = 12; shift >= 0; shift -= 4)
                if ((n >> shift) || !shift) out += "0123456789abcdef"[(n >> shift) & 15];
            ++i;
        }
        return out;
    }

    friend bool operator==(const address& a, const address& b) noexcept {
        return a.v6_ == b.v6_ && a.bytes_ == b.bytes_;
    }
    friend bool operator!=(const address& a, const address& b) noexcept { return !(a == b); }
};

inline result<address> parse(std::string_view input) {
    if (input.empty() || input.size() > 45) return errc::invalid_data;
    if (input.find(':') == input.npos) {
        ipv4 bytes{};
        if (!detail::dotted(input, bytes.data())) return errc::invalid_data;
        return address(bytes);
    }
    ipv6 bytes{};
    std::size_t used = 0;
    const auto split = input.find("::");
    if (split == input.npos) {
        if (!detail::groups(input, true, bytes, used) || used != 16) return errc::invalid_data;
    } else {
        if (!detail::groups(input.substr(0, split), false, bytes, used)) return errc::invalid_data;
        ipv6 tail{};
        std::size_t n = 0;
        if (!detail::groups(input.substr(split + 2), true, tail, n) || used + n >= 16)
            return errc::invalid_data;
        std::copy_n(tail.begin(), n, bytes.end() - n);
    }
    return address(bytes);
}

// ASCII DNS names only. Numeric hosts must pass the strict address parser
// instead of being reinterpreted by a platform resolver (e.g. "127.1").
inline bool is_dns_name(std::string_view s) {
    if (s.empty()) return false;
    if (s.back() == '.') s.remove_suffix(1);
    if (s.empty() || s.size() > 253 || s.back() == '.') return false;
    bool numeric = true;
    auto digit = [](char c) { return '0' <= c && c <= '9'; };
    auto hex = [&](char c) { return digit(c) || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F'); };
    while (!s.empty()) {
        const auto dot = s.find('.');
        auto label = s.substr(0, dot);
        if (label.empty() || label.size() > 63 || label.front() == '-' || label.back() == '-')
            return false;
        for (char c : label)
            if (!digit(c) && !(c >= 'a' && c <= 'z') && !(c >= 'A' && c <= 'Z') && c != '-')
                return false;
        const bool hex_number = label.size() > 2 && label[0] == '0' &&
                                (label[1] == 'x' || label[1] == 'X') &&
                                std::all_of(label.begin() + 2, label.end(), hex);
        numeric = numeric && (hex_number || std::all_of(label.begin(), label.end(), digit));
        if (dot == s.npos) break;
        s.remove_prefix(dot + 1);
    }
    return !numeric;
}

struct endpoint {
    address host;
    std::uint16_t port;

    std::string str() const {
        return (host.is_v6() ? "[" + host.str() + "]:" : host.str() + ":") + std::to_string(port);
    }
};

inline result<std::uint16_t> parse_port(std::string_view value) {
    unsigned n;
    if (!detail::decimal(value, 65535, n)) return errc::invalid_data;
    return static_cast<std::uint16_t>(n);
}

inline result<endpoint> parse_endpoint(std::string_view s) {
    const auto sep = s.rfind(':');
    if (sep == s.npos || !sep) return errc::invalid_data;
    auto host = s.substr(0, sep);
    const bool bracketed = host.front() == '[';
    if (bracketed) {
        if (host.back() != ']') return errc::invalid_data;
        host = host.substr(1, host.size() - 2);
    }
    auto a = parse(host);
    auto port = parse_port(s.substr(sep + 1));
    if (!a || !port || bracketed != a->is_v6()) return errc::invalid_data;
    return endpoint{*a, *port};
}

class network {
    address base_;
    unsigned prefix_;

    static address masked(const address& ip, unsigned prefix) noexcept {
        ipv6 b{};
        for (std::size_t i = 0; prefix; ++i) {
            const auto bits = prefix < 8 ? prefix : 8;
            b[i] = static_cast<std::uint8_t>(ip.data()[i] & (0xffu << (8 - bits)));
            prefix -= bits;
        }
        if (ip.is_v4()) return address(ipv4{b[0], b[1], b[2], b[3]});
        return address(b);
    }

    network(const address& ip, unsigned prefix) : base_(masked(ip, prefix)), prefix_(prefix) {}
    friend result<network> parse_cidr(std::string_view);

public:
    address base() const noexcept { return base_; }
    unsigned prefix() const noexcept { return prefix_; }
    bool contains(const address& ip) const noexcept {
        return ip.is_v6() == base_.is_v6() && masked(ip, prefix_) == base_;
    }
    std::string str() const { return base_.str() + "/" + std::to_string(prefix_); }
};

inline result<network> parse_cidr(std::string_view s) {
    const auto slash = s.find('/');
    if (slash == s.npos) return errc::invalid_data;
    auto ip = parse(s.substr(0, slash));
    unsigned bits;
    if (!ip || !detail::decimal(s.substr(slash + 1), ip->is_v4() ? 32 : 128, bits))
        return errc::invalid_data;
    return network(*ip, bits);
}

} // namespace cpx::ip
