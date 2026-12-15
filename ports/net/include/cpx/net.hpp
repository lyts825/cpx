#pragma once

#include <asio/io_context.hpp>
#include <asio/ip/tcp.hpp>
#include <asio/ip/udp.hpp>
#include <cpx/ip.hpp>
#include <cpx/result.hpp>
#include <algorithm>
#include <chrono>
#include <cstddef>
#include <cstdint>
#include <memory>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

namespace cpx::net {

using ip::endpoint;
using timeout = std::chrono::milliseconds;
inline constexpr timeout default_timeout{5000};
inline constexpr std::size_t max_read = 16u << 20;
inline constexpr std::size_t max_datagram = 65507;

inline endpoint loopback(std::uint16_t port = 0) {
    return {ip::address(ip::ipv4{127, 0, 0, 1}), port};
}

inline bool timed_out(cpx::error e) noexcept {
    return e.code == errc::unavailable && e.native == static_cast<int>(asio::error::timed_out);
}

namespace detail {

using tcp = asio::ip::tcp;
using udp = asio::ip::udp;
using clock = std::chrono::steady_clock;
using status = asio::error_code;

inline bool valid(timeout limit) {
    return limit.count() > 0 && limit <= std::chrono::hours(24);
}

inline error failure(status ec) {
    if (ec == asio::error::message_size) return {errc::too_large, ec.value()};
    if (ec == asio::error::timed_out || ec == asio::error::connection_refused ||
        ec == asio::error::network_unreachable || ec == asio::error::host_unreachable)
        return {errc::unavailable, ec.value()};
    if (ec == asio::error::access_denied) return {errc::permission_denied, ec.value()};
    if (ec == asio::error::address_in_use) return {errc::already_exists, ec.value()};
    return {errc::io_error, ec.value()};
}

template<class Protocol>
inline typename Protocol::endpoint native(const endpoint& ep) {
    if (ep.host.is_v4()) {
        asio::ip::address_v4::bytes_type b;
        std::copy_n(ep.host.data(), 4, b.begin());
        return {asio::ip::address_v4(b), ep.port};
    }
    asio::ip::address_v6::bytes_type b;
    std::copy_n(ep.host.data(), 16, b.begin());
    return {asio::ip::address_v6(b), ep.port};
}

template<class End>
inline result<endpoint> from_native(const End& ep) {
    auto a = ep.address();
    if (a.is_v4()) return endpoint{ip::address(a.to_v4().to_bytes()), ep.port()};
    if (a.to_v6().scope_id()) return errc::invalid_data;
    return endpoint{ip::address(a.to_v6().to_bytes()), ep.port()};
}

// One owner and one outstanding operation per channel. Cancel and drain before
// any buffer or captured reference goes out of scope. A completion racing the
// deadline may already have transferred bytes, so preserve a successful result.
template<class Socket>
struct channel {
    asio::io_context context;
    Socket socket{context};

    template<class Start>
    status wait(clock::time_point until, Start start) {
        if (clock::now() >= until) return asio::error::timed_out;
        context.restart();
        status result;
        bool done = false;
        start([&](status ec) { result = ec; done = true; });
        context.run_until(until);
        if (!done) {
            status ignored;
            socket.cancel(ignored);
            if (ignored) socket.close(ignored);
            context.restart();
            context.run();
            if (result == asio::error::operation_aborted) return asio::error::timed_out;
        }
        return result;
    }

    result<endpoint> local() const {
        status ec;
        auto ep = socket.local_endpoint(ec);
        if (ec) return failure(ec);
        return from_native(ep);
    }
};

} // namespace detail

// Name service is synchronous. Socket deadlines start after the resolver returns.
inline result<std::vector<endpoint>> resolve(std::string_view host, unsigned port) {
    if (!port || port > 65535) return errc::invalid_argument;
    auto a = ip::parse(host);
    if (a) return std::vector<endpoint>{{*a, static_cast<std::uint16_t>(port)}};
    if (!ip::is_dns_name(host)) return errc::invalid_argument;
    asio::io_context context;
    detail::tcp::resolver resolver(context);
    detail::status ec;
    auto list = resolver.resolve(std::string(host), std::to_string(port),
                                 asio::ip::resolver_base::numeric_service, ec);
    if (ec) {
        if (ec == asio::error::host_not_found) return {errc::not_found, ec.value()};
        return {errc::unavailable, ec.value()};
    }
    std::vector<endpoint> out;
    for (const auto& entry : list) {
        auto ep = detail::from_native(entry.endpoint());
        if (ep && std::none_of(out.begin(), out.end(), [&](const endpoint& old) {
                return old.host == ep->host;
            })) out.push_back(*ep);
    }
    if (out.empty()) return errc::not_found;
    return out;
}

class tcp_stream {
    using channel = detail::channel<detail::tcp::socket>;
    std::unique_ptr<channel> p_ = std::make_unique<channel>();
    tcp_stream() = default;
    friend class tcp_listener;

    static result<tcp_stream> dial(const endpoint& peer, detail::clock::time_point deadline) {
        if (!peer.port || peer.host.is_unspecified()) return errc::invalid_argument;
        tcp_stream out;
        auto dest = detail::native<detail::tcp>(peer);
        auto ec = out.p_->wait(deadline, [&](auto done) { out.p_->socket.async_connect(dest, done); });
        if (ec) return detail::failure(ec);
        return out;
    }

    result<std::string> receive(std::size_t count, timeout limit, bool exact) {
        if (!p_ || !detail::valid(limit) || (!exact && !count)) return errc::invalid_argument;
        if (count > max_read) return errc::too_large;
        auto end = detail::clock::now() + limit;
        std::string data(count, '\0');
        std::size_t used = 0;
        while (used < count) {
            const auto before = used;
            auto ec = p_->wait(end, [&](auto done) {
                p_->socket.async_read_some(asio::buffer(data.data() + used, count - used),
                    [&, done](detail::status status, std::size_t n) { used += n; done(status); });
            });
            if (ec || used == before) {
                if (!ec) ec = asio::error::eof;
                if (!exact && ec == asio::error::eof) break;
                if (exact && used) close();
                return detail::failure(ec);
            }
            if (!exact) break;
        }
        data.resize(used);
        return data;
    }

public:
    static result<tcp_stream> connect(const endpoint& peer, timeout limit = default_timeout) {
        if (!detail::valid(limit)) return errc::invalid_argument;
        return dial(peer, detail::clock::now() + limit);
    }

    static result<tcp_stream> connect(std::string_view host, unsigned port,
                                      timeout limit = default_timeout) {
        if (!detail::valid(limit)) return errc::invalid_argument;
        auto peers = resolve(host, port);
        if (!peers) return peers.error();
        auto end = detail::clock::now() + limit;
        error last{errc::unavailable};
        auto remaining = static_cast<detail::clock::duration::rep>(peers->size());
        for (const auto& peer : *peers) {
            // Leave time for the next address family even when the first one
            // does not respond. An early refusal returns its unused time.
            auto now = detail::clock::now();
            if (now >= end) return detail::failure(asio::error::timed_out);
            auto stream = dial(peer, now + (end - now) / remaining);
            if (stream) return stream;
            last = stream.error();
            --remaining;
        }
        return last;
    }

    result<endpoint> local() const {
        if (!p_) return errc::invalid_argument;
        return p_->local();
    }
    result<endpoint> remote() const {
        if (!p_) return errc::invalid_argument;
        detail::status ec;
        auto peer = p_->socket.remote_endpoint(ec);
        if (ec) return detail::failure(ec);
        return detail::from_native(peer);
    }

    // A successful empty read means orderly EOF. Exact reads never return short data.
    result<std::string> read_some(std::size_t capacity = 8192, timeout limit = default_timeout) {
        return receive(capacity, limit, false);
    }
    result<std::string> read_exact(std::size_t count, timeout limit = default_timeout) {
        return receive(count, limit, true);
    }

    result<void> write_all(std::string_view data, timeout limit = default_timeout) {
        if (!p_ || !detail::valid(limit)) return errc::invalid_argument;
        auto end = detail::clock::now() + limit;
        while (!data.empty()) {
            std::size_t sent = 0;
            auto ec = p_->wait(end, [&](auto done) {
                p_->socket.async_write_some(asio::buffer(data.data(), data.size()),
                    [&, done](detail::status status, std::size_t n) { sent = n; done(status); });
            });
            if (ec || !sent) {
                close(); // Do not retry a partially written message on this connection.
                if (ec) return detail::failure(ec);
                return errc::io_error;
            }
            data.remove_prefix(sent);
        }
        return {};
    }

    result<void> shutdown_send() {
        if (!p_) return errc::invalid_argument;
        detail::status ec;
        p_->socket.shutdown(asio::socket_base::shutdown_send, ec);
        if (ec) return detail::failure(ec);
        return {};
    }
    void close() noexcept { p_.reset(); }
};

class tcp_listener {
    using channel = detail::channel<detail::tcp::acceptor>;
    std::unique_ptr<channel> p_ = std::make_unique<channel>();
    tcp_listener() = default;

public:
    static result<tcp_listener> listen(const endpoint& bind_to = loopback(), int backlog = 64) {
        if (backlog <= 0) return errc::invalid_argument;
        tcp_listener out;
        auto ep = detail::native<detail::tcp>(bind_to);
        detail::status ec;
        auto& socket = out.p_->socket;
        socket.open(ep.protocol(), ec);
        if (!ec) socket.bind(ep, ec);
        if (!ec) socket.listen(backlog, ec);
        if (ec) return detail::failure(ec);
        return out;
    }

    result<endpoint> local() const {
        if (!p_) return errc::invalid_argument;
        return p_->local();
    }

    result<tcp_stream> accept(timeout limit = default_timeout) {
        if (!p_ || !detail::valid(limit)) return errc::invalid_argument;
        tcp_stream peer;
        auto ec = p_->wait(detail::clock::now() + limit, [&](auto done) {
            p_->socket.async_accept(peer.p_->socket, done);
        });
        if (ec) return detail::failure(ec);
        return peer;
    }
    void close() noexcept { p_.reset(); }
};

struct datagram {
    endpoint from;
    std::string data;
};

class udp_socket {
    using channel = detail::channel<detail::udp::socket>;
    std::unique_ptr<channel> p_ = std::make_unique<channel>();
    udp_socket() = default;
public:
    static result<udp_socket> bind(const endpoint& bind_to = loopback()) {
        udp_socket out;
        auto ep = detail::native<detail::udp>(bind_to);
        detail::status ec;
        out.p_->socket.open(ep.protocol(), ec);
        if (!ec) out.p_->socket.bind(ep, ec);
        if (ec) return detail::failure(ec);
        return out;
    }

    result<endpoint> local() const {
        if (!p_) return errc::invalid_argument;
        return p_->local();
    }

    result<void> send_to(const endpoint& peer, std::string_view data,
                         timeout limit = default_timeout) {
        if (!p_ || !peer.port || peer.host.is_unspecified() || !detail::valid(limit))
            return errc::invalid_argument;
        if (data.size() > max_datagram) return errc::too_large;
        auto dest = detail::native<detail::udp>(peer);
        std::size_t sent = 0;
        auto ec = p_->wait(detail::clock::now() + limit, [&](auto done) {
            p_->socket.async_send_to(asio::buffer(data.data(), data.size()), dest,
                [&, done](detail::status status, std::size_t n) { sent = n; done(status); });
        });
        if (ec) return detail::failure(ec);
        if (sent != data.size()) return errc::io_error;
        return {};
    }

    result<datagram> receive(std::size_t capacity = max_datagram, timeout limit = default_timeout) {
        if (!p_ || !detail::valid(limit)) return errc::invalid_argument;
        if (capacity > max_datagram) return errc::too_large;
        // One extra byte detects truncation even on systems returning a short success.
        std::string data(capacity + 1, '\0');
        detail::udp::endpoint from;
        std::size_t received = 0;
        auto ec = p_->wait(detail::clock::now() + limit, [&](auto done) {
            p_->socket.async_receive_from(asio::buffer(data), from,
                [&, done](detail::status status, std::size_t n) { received = n; done(status); });
        });
        if (ec) return detail::failure(ec);
        if (received > capacity) return errc::too_large;
        auto ep = detail::from_native(from);
        if (!ep) return ep.error();
        data.resize(received);
        return datagram{*ep, std::move(data)};
    }
    void close() noexcept { p_.reset(); }
};

} // namespace cpx::net
