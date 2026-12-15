#pragma once

#include <cpx/codec.hpp>
#include <cpx/ip.hpp>
#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

namespace cpx::url {

inline constexpr std::size_t max_length = 16 * 1024;
inline constexpr std::size_t max_fields = 1024;
using fields = std::vector<std::pair<std::string, std::string>>;

namespace detail {

constexpr bool digit(char c) noexcept { return '0' <= c && c <= '9'; }
constexpr bool letter(char c) noexcept {
    return ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z');
}
constexpr bool hex(char c) noexcept {
    return digit(c) || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F');
}
inline std::string lower(std::string_view s) {
    std::string out(s);
    for (char& c : out)
        if ('A' <= c && c <= 'Z') c = static_cast<char>(c - 'A' + 'a');
    return out;
}

inline bool valid_component(std::string_view s, bool allow_question) {
    for (std::size_t i = 0; i < s.size(); ++i) {
        char c = s[i];
        if (letter(c) || digit(c) || (allow_question && c == '?') ||
            std::string_view("-._~!$&'()*+,;=:@/").find(c) != s.npos) continue;
        if (c != '%' || s.size() - i < 3 || !hex(s[i+1]) || !hex(s[i+2])) return false;
        i += 2;
    }
    return true;
}

inline result<fields> decode_fields(std::string_view s, bool form) {
    if (s.size() > max_length) return errc::too_large;
    fields out;
    while (!s.empty()) {
        const auto amp = s.find('&');
        auto pair = s.substr(0, amp);
        if (!pair.empty()) {
            if (out.size() == max_fields) return errc::too_large;
            const auto eq = pair.find('=');
            auto decode = [form](std::string_view v) -> result<std::string> {
                if (!form || v.find('+') == v.npos) return codec::percent_decode(v);
                std::string tmp(v);
                std::replace(tmp.begin(), tmp.end(), '+', ' ');
                return codec::percent_decode(tmp);
            };
            auto key = decode(pair.substr(0, eq));
            auto val = decode(eq == pair.npos ? std::string_view{} : pair.substr(eq + 1));
            if (!key || !val) return errc::invalid_data;
            out.emplace_back(std::move(*key), std::move(*val));
        }
        if (amp == s.npos) break;
        s.remove_prefix(amp + 1);
    }
    return out;
}

inline std::string escape_form(std::string_view value) {
    constexpr char digits[] = "0123456789ABCDEF";
    std::string out;
    for (unsigned char c : value) {
        if (c == ' ') out += '+';
        else if (letter(c) || digit(c) || c == '*' || c == '-' || c == '.' || c == '_')
            out += static_cast<char>(c);
        else { out += '%'; out += digits[c >> 4]; out += digits[c & 15]; }
    }
    return out;
}

} // namespace detail

// Query strings keep literal '+'. HTML forms use '+' for a space.
inline result<fields> parse_query(std::string_view s) { return detail::decode_fields(s, false); }
inline result<fields> parse_form(std::string_view s) { return detail::decode_fields(s, true); }

inline result<std::string> encode_form(const fields& values) {
    if (values.size() > max_fields) return errc::too_large;
    std::string out;
    for (const auto& pair : values) {
        if (pair.first.size() > max_length || pair.second.size() > max_length)
            return errc::too_large;
        if (!out.empty()) out += '&';
        out += detail::escape_form(pair.first);
        out += '=';
        out += detail::escape_form(pair.second);
        if (out.size() > max_length) return errc::too_large;
    }
    return out;
}

class address {
    std::string scheme_, host_, path_, query_, fragment_;
    std::uint16_t port_ = 0;
    bool explicit_port_ = false, has_query_ = false, has_fragment_ = false;
    address() = default;
    friend result<address> parse(std::string_view);

public:
    const std::string& scheme() const noexcept { return scheme_; }
    const std::string& host() const noexcept { return host_; }
    std::uint16_t port() const noexcept { return port_; }
    bool explicit_port() const noexcept { return explicit_port_; }
    bool secure() const noexcept { return scheme_ == "https" || scheme_ == "wss"; }
    const std::string& path() const noexcept { return path_; }
    const std::string& query() const noexcept { return query_; }
    const std::string& fragment() const noexcept { return fragment_; }
    result<fields> params() const { return parse_query(query_); }

    std::string authority() const {
        std::string s = host_.find(':') == host_.npos ? host_ : "[" + host_ + "]";
        if (explicit_port_) s += ":" + std::to_string(port_);
        return s;
    }
    std::string origin() const { return scheme_ + "://" + authority(); }
    std::string target() const { return has_query_ ? path_ + "?" + query_ : path_; }
    std::string str() const {
        std::string s = origin() + target();
        if (has_fragment_) s += "#" + fragment_;
        return s;
    }

    // Append unescaped data as one path segment. Keep existing escapes intact.
    result<void> append_segment(std::string_view value) {
        if (value.empty() || value == "." || value == "..") return errc::invalid_argument;
        if (value.size() > max_length) return errc::too_large;
        auto segment = codec::percent_encode(value);
        if (path_.empty() || path_.back() != '/') segment.insert(0, 1, '/');
        if (str().size() + segment.size() > max_length) return errc::too_large;
        path_ += segment;
        return {};
    }

    result<void> add_param(std::string_view name, std::string_view value) {
        if (name.size() > max_length || value.size() > max_length) return errc::too_large;
        if (std::count(query_.begin(), query_.end(), '&') >= static_cast<std::ptrdiff_t>(max_fields-1))
            return errc::too_large;
        std::string pair = codec::percent_encode(name) + "=" + codec::percent_encode(value);
        if (!query_.empty()) pair.insert(0, 1, '&');
        if (str().size() + pair.size() + !has_query_ > max_length) return errc::too_large;
        query_ += pair;
        has_query_ = true;
        return {};
    }
};

inline result<address> parse(std::string_view s) {
    if (s.size() > max_length) return errc::too_large;
    const auto sep = s.find("://");
    if (sep == s.npos) return errc::invalid_data;
    address out;
    out.scheme_ = detail::lower(s.substr(0, sep));
    if (!out.secure() && out.scheme_ != "http" && out.scheme_ != "ws")
        return errc::invalid_data;
    out.port_ = out.secure() ? 443 : 80;
    s.remove_prefix(sep + 3);
    auto authority = s.substr(0, s.find_first_of("/?#"));
    if (authority.empty() || authority.find('@') != s.npos) return errc::invalid_data;
    s.remove_prefix(authority.size());

    if (authority.front() == '[') {
        const auto close = authority.find(']');
        if (close == s.npos) return errc::invalid_data;
        auto ipv6 = ip::parse(authority.substr(1, close - 1));
        if (!ipv6 || !ipv6->is_v6()) return errc::invalid_data;
        out.host_ = ipv6->str();
        authority.remove_prefix(close + 1);
    } else {
        auto host = authority.substr(0, authority.find(':'));
        auto literal = ip::parse(host);
        if (literal ? !literal->is_v4() : !ip::is_dns_name(host)) return errc::invalid_data;
        out.host_ = detail::lower(host);
        authority.remove_prefix(host.size());
    }
    if (!authority.empty()) {
        if (authority.front() != ':') return errc::invalid_data;
        auto port = ip::parse_port(authority.substr(1));
        if (!port || *port == 0) return errc::invalid_data;
        out.port_ = *port;
        out.explicit_port_ = true;
    }
    const auto hash = s.find('#');
    if (hash != s.npos) {
        out.has_fragment_ = true;
        out.fragment_ = s.substr(hash + 1);
        s = s.substr(0, hash);
    }
    const auto question = s.find('?');
    if (question != s.npos) {
        out.has_query_ = true;
        out.query_ = s.substr(question + 1);
        s = s.substr(0, question);
    }
    out.path_ = s.empty() ? "/" : std::string(s);
    if (!detail::valid_component(out.path_, false) || !detail::valid_component(out.query_, true) ||
        !detail::valid_component(out.fragment_, true)) return errc::invalid_data;
    if (out.str().size() > max_length) return errc::too_large;
    return out;
}

} // namespace cpx::url
