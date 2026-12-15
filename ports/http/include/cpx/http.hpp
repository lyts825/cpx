#pragma once

#include <cpx/result.hpp>
#include <cpx/url.hpp>
#include <httplib.h>
#include <chrono>
#include <cstddef>
#include <optional>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

namespace cpx::http {

using headers = std::vector<std::pair<std::string, std::string>>;

struct options {
    http::headers headers;
    std::chrono::milliseconds timeout{10000};
    std::size_t max_bytes = 8 * 1024 * 1024;
    std::string ca_pem; // Empty selects system roots. A PEM bundle replaces them for this call.
};

namespace detail {

inline bool equal_name(std::string_view a, std::string_view b) noexcept {
    if (a.size() != b.size()) return false;
    auto fold = [](char c) { return 'A' <= c && c <= 'Z' ? c + ('a' - 'A') : int(c); };
    for (std::size_t i = 0; i < a.size(); ++i)
        if (fold(a[i]) != fold(b[i])) return false;
    return true;
}

inline bool valid_header(std::string_view name, std::string_view value, bool websocket) {
    if (name.empty()) return false;
    for (char c : name) {
        if (('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9'))
            continue;
        if (std::string_view("!#$%&'*+-.^_\x60|~").find(c) == name.npos) return false;
    }
    for (unsigned char c : value)
        if ((c < 32 && c != '\t') || c == 127) return false;
    // The transport owns routing, message framing and the upgrade handshake.
    for (const char* key : {"Host", "Content-Length", "Transfer-Encoding", "Connection",
                            "Proxy-Authorization", "Proxy-Connection", "Keep-Alive", "Expect",
                            "Trailer", "TE", "Upgrade"})
        if (equal_name(name, key)) return false;
    return !websocket || !equal_name(name.substr(0, 14), "Sec-WebSocket-");
}

inline result<httplib::Headers> prepare(const options& opts, bool secure, bool websocket) {
    if (opts.timeout.count() <= 0 || opts.timeout > std::chrono::hours(24) || !opts.max_bytes)
        return errc::invalid_argument;
    if (opts.ca_pem.size() > 4 * 1024 * 1024 || opts.headers.size() > 100)
        return errc::too_large;
    if (!opts.ca_pem.empty()) {
        if (!secure) return errc::invalid_argument;
        if (opts.ca_pem.find('\0') != std::string::npos ||
            opts.ca_pem.find("-----BEGIN CERTIFICATE-----") == std::string::npos ||
            opts.ca_pem.find("-----END CERTIFICATE-----") == std::string::npos)
            return errc::invalid_data;
    }
    httplib::Headers out;
    std::size_t left = 64 * 1024;
    for (const auto& [name, value] : opts.headers) {
        if (name.size() > left || value.size() > left - name.size()) return errc::too_large;
        left -= name.size() + value.size();
        if (!valid_header(name, value, websocket)) return errc::invalid_argument;
        out.emplace(name, value);
    }
    return out;
}

template<class Client>
inline void configure(Client& client, const options& opts, bool secure) {
    client.set_connection_timeout(opts.timeout);
    client.set_read_timeout(opts.timeout);
    client.set_write_timeout(opts.timeout);
    if (secure) {
        client.enable_server_certificate_verification(true);
        client.enable_server_hostname_verification(true);
        if (!opts.ca_pem.empty()) {
            client.enable_system_ca(false);
            client.load_ca_cert_store(opts.ca_pem.c_str(), opts.ca_pem.size());
        }
    }
}

inline cpx::error transport_error(httplib::Error e) noexcept {
    using E = httplib::Error;
    auto code = errc::io_error;
    switch (e) {
    case E::ExceedMaxPayloadSize: case E::ExceedUriMaxLength:
        code = errc::too_large; break;
    case E::Connection: case E::ConnectionTimeout: case E::Timeout:
        code = errc::unavailable; break;
    case E::SSLServerVerification: case E::SSLServerHostnameVerification:
        code = errc::permission_denied; break;
    case E::InvalidRequestLine: case E::InvalidHTTPMethod: case E::InvalidHeaders:
        code = errc::invalid_argument; break;
    case E::HTTPParsing: case E::SSLLoadingCerts: case E::WebSocketHandshake:
        code = errc::invalid_data; break;
    default: break;
    }
    return {code, static_cast<int>(e)};
}

} // namespace detail

struct response {
    int status;
    http::headers headers;
    std::string body;

    bool ok() const noexcept { return status >= 200 && status < 300; }
    std::optional<std::string> header(std::string_view name) const {
        for (const auto& pair : headers)
            if (detail::equal_name(pair.first, name)) return pair.second;
        return std::nullopt;
    }
};

// Each request owns its connection and trust settings. A non-2xx status is
// still a response, so that callers can inspect errors and decide on redirects.
inline result<response> request(std::string_view method, std::string_view uri,
                                std::string_view body = {}, const options& opts = {}) {
    if (method != "GET" && method != "HEAD" && method != "POST" && method != "PUT" &&
        method != "PATCH" && method != "DELETE" && method != "OPTIONS")
        return errc::invalid_argument;
    if (!body.empty() && (method == "HEAD" || method == "GET")) return errc::invalid_argument;
    auto dest = url::parse(uri);
    if (!dest) return dest.error();
    if (dest->scheme() != "http" && dest->scheme() != "https") return errc::invalid_argument;
    auto fields = detail::prepare(opts, dest->secure(), false);
    if (!fields) return fields.error();
    httplib::Client client(dest->origin());
    if (!client.is_valid()) return errc::unavailable;
    detail::configure(client, opts, dest->secure());
    client.set_max_timeout(opts.timeout);
    client.set_follow_location(false);
    client.set_path_encode(false);
    client.set_decompress(false);
    client.set_payload_max_length(opts.max_bytes);

    httplib::Request req;
    req.method = method;
    req.path = dest->target();
    req.headers = std::move(*fields);
    req.body = body;
    // cpp-httplib 0.70 starts this clock in its method helpers, but send(Request)
    // passes the time_point::min() sentinel straight to the total timeout check.
    req.start_time_ = std::chrono::steady_clock::now();
    auto reply = client.send(req);
    if (!reply) return detail::transport_error(reply.error());
    response out{reply->status, {}, std::move(reply->body)};
    out.headers.reserve(reply->headers.size());
    for (const auto& pair : reply->headers) out.headers.emplace_back(pair.first, pair.second);
    return out;
}

inline result<response> get(std::string_view uri, const options& opts = {}) {
    return request("GET", uri, {}, opts);
}
inline result<response> head(std::string_view uri, const options& opts = {}) {
    return request("HEAD", uri, {}, opts);
}
inline result<response> post(std::string_view uri, std::string_view body, const options& opts = {}) {
    return request("POST", uri, body, opts);
}
inline result<response> post_json(std::string_view uri, std::string_view json, options opts = {}) {
    for (const auto& pair : opts.headers)
        if (detail::equal_name(pair.first, "Content-Type")) return errc::invalid_argument;
    opts.headers.emplace_back("Content-Type", "application/json");
    return post(uri, json, opts);
}
inline result<response> post_form(std::string_view uri, const url::fields& values, options opts = {}) {
    auto body = url::encode_form(values);
    if (!body) return body.error();
    for (const auto& pair : opts.headers)
        if (detail::equal_name(pair.first, "Content-Type")) return errc::invalid_argument;
    opts.headers.emplace_back("Content-Type", "application/x-www-form-urlencoded");
    return post(uri, *body, opts);
}

} // namespace cpx::http
