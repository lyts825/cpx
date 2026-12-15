#pragma once

#include <cpx/http.hpp>
#include <cpx/result.hpp>
#include <cpx/url.hpp>
#include <utf8.h>
#include <cstddef>
#include <cstdint>
#include <memory>
#include <string>
#include <string_view>
#include <utility>

namespace cpx::websocket {

using options = http::options;
enum class kind { text, binary, closed };

struct message {
    kind type;
    std::string data; // For kind::closed this is the peer's close reason.
    std::uint16_t close_code = 0;
};

inline bool timed_out(cpx::error e) noexcept {
    return e.code == errc::unavailable && e.native == static_cast<int>(httplib::Error::Timeout);
}

// A move-only, synchronous connection. Send and receive on one thread at a time.
class client {
    using transport = httplib::ws::WebSocketClient;
    std::unique_ptr<transport> socket_;
    std::size_t limit_;

    client(std::unique_ptr<transport> socket, std::size_t limit)
        : socket_(std::move(socket)), limit_(limit) {}

public:
    static result<client> connect(std::string_view uri, const options& opts = {}) {
        auto dest = url::parse(uri);
        if (!dest) return dest.error();
        if ((dest->scheme() != "ws" && dest->scheme() != "wss") || uri.find('#') != uri.npos)
            return errc::invalid_argument;
        auto fields = http::detail::prepare(opts, dest->secure(), true);
        if (!fields) return fields.error();
        auto socket = std::make_unique<transport>(dest->str(), *fields);
        if (!socket->is_valid()) return errc::unavailable;
        http::detail::configure(*socket, opts, dest->secure());
        socket->set_websocket_max_message_length(opts.max_bytes);
        auto handshake = socket->connect();
        if (!handshake) return http::detail::transport_error(handshake.error());
        return client(std::move(socket), opts.max_bytes);
    }

    bool is_open() const { return socket_ && socket_->is_open(); }

    result<void> send_text(std::string_view text) {
        if (!is_open()) return errc::unavailable;
        if (text.size() > limit_) return errc::too_large;
        if (!utf8::is_valid(text.begin(), text.end())) return errc::invalid_data;
        if (!socket_->send(std::string(text))) return errc::io_error;
        return {};
    }

    result<void> send_binary(std::string_view bytes) {
        if (!is_open()) return errc::unavailable;
        if (bytes.size() > limit_) return errc::too_large;
        if (!socket_->send(bytes.empty() ? "" : bytes.data(), bytes.size())) return errc::io_error;
        return {};
    }

    // A read timeout is recoverable. A peer close is delivered exactly once.
    result<message> receive() {
        if (!is_open()) return errc::unavailable;
        std::string data;
        switch (socket_->read(data)) {
        case httplib::ws::Text: return message{kind::text, std::move(data)};
        case httplib::ws::Binary: return message{kind::binary, std::move(data)};
        case httplib::ws::Timeout: return http::detail::transport_error(httplib::Error::Timeout);
        case httplib::ws::Fail: break;
        }
        const auto status = socket_->close_status();
        auto reason = socket_->close_reason();
        socket_.reset();
        if (status == httplib::ws::CloseStatus::Abnormal) return errc::io_error;
        return message{kind::closed, std::move(reason), static_cast<std::uint16_t>(status)};
    }

    void close() {
        if (is_open()) socket_->close();
        socket_.reset();
    }
};

} // namespace cpx::websocket
