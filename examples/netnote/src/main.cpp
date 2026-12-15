#include <cpx/net.hpp>
#include <cpx/http.hpp>
#include <cpx/process_args.hpp>
#include <cpx/url.hpp>
#include <cpx/websocket.hpp>
#include <httplib.h>
#include <utf8.h>
#include <iostream>
#include <mutex>
#include <string>
#include <thread>
#include <utility>

namespace net = cpx::net;
namespace ws = cpx::websocket;
using cpx::errc;
using cpx::result;

result<std::string> publish(int port, const std::string& text) {
    const auto host = "127.0.0.1:" + std::to_string(port);
    auto posted = cpx::http::post_form("http://" + host + "/notes", {{"text", text}});
    if (!posted) return posted.error();
    if (posted->status != 201) return {errc::io_error, posted->status};

    auto events = ws::client::connect("ws://" + host + "/latest");
    if (!events) return events.error();
    auto note = events->receive();
    events->close();
    if (!note) return note.error();
    if (note->type != ws::kind::text) return errc::invalid_data;
    return std::move(note->data);
}

// The server lives only for this call and listens only on the loopback address.
result<std::string> web_note(const std::string& text) {
    std::mutex mutex;
    std::string latest;
    httplib::Server server;
    server.new_task_queue = [] { return new httplib::ThreadPool(2, 2, 8); };
    server.set_payload_max_length(cpx::url::max_length);
    server.Post("/notes", [&](const httplib::Request& req, httplib::Response& res) {
        auto fields = cpx::url::parse_form(req.body);
        if (!fields || fields->size() != 1 || fields->front().first != "text") {
            res.status = 400;
            return;
        }
        const auto& value = fields->front().second;
        if (!utf8::is_valid(value.begin(), value.end())) {
            res.status = 400;
            return;
        }
        std::lock_guard<std::mutex> lock(mutex);
        latest = value;
        res.status = 201;
    });
    server.WebSocket("/latest", [&](const httplib::Request&, httplib::ws::WebSocket& socket) {
        std::string note;
        {
            std::lock_guard<std::mutex> lock(mutex);
            note = latest;
        }
        socket.send(note);
    });

    const int port = server.bind_to_any_port("127.0.0.1");
    if (port <= 0) return errc::unavailable;
    std::thread worker([&] { server.listen_after_bind(); });
    server.wait_until_ready();
    auto received = server.is_running() ? publish(port, text) : result<std::string>(errc::unavailable);
    server.stop();
    worker.join();
    return received;
}

result<std::string> tcp_note(const std::string& text) {
    auto inbox = net::tcp_listener::listen();
    if (!inbox) return inbox.error();
    auto address = inbox->local();
    if (!address) return address.error();
    auto sender = net::tcp_stream::connect(*address);
    if (!sender) return sender.error();
    auto receiver = inbox->accept();
    if (!receiver) return receiver.error();
    auto sent = sender->write_all(text);
    if (!sent) return sent.error();
    // This small demo sends exactly one message of a known byte length.
    return receiver->read_exact(text.size());
}

result<std::string> udp_note(const std::string& text) {
    auto receiver = net::udp_socket::bind();
    if (!receiver) return receiver.error();
    auto address = receiver->local();
    if (!address) return address.error();
    auto sender = net::udp_socket::bind();
    if (!sender) return sender.error();
    auto sent = sender->send_to(*address, text);
    if (!sent) return sent.error();
    auto note = receiver->receive(4096);
    if (!note) return note.error();
    return std::move(note->data);
}

int main(int argc, char** argv) {
    constexpr auto usage = "Usage: netnote [web|tcp|udp] [--] [UTF-8 text, 1-4096 bytes]\n";
    auto args = cpx::args::parse_main(argc, argv, {});
    if (!args || args->positionals().size() > 2) {
        std::cerr << usage;
        return 2;
    }
    const auto& values = args->positionals();
    const std::string mode = values.empty() ? "web" : values[0];
    const std::string text = values.size() < 2 ? "Build #42 + review" : values[1];
    if ((mode != "web" && mode != "tcp" && mode != "udp") || text.empty() ||
        text.size() > 4096 || !utf8::is_valid(text.begin(), text.end())) {
        std::cerr << usage;
        return 2;
    }
    auto received = mode == "web" ? web_note(text)
                  : mode == "tcp" ? tcp_note(text) : udp_note(text);
    if (!received) {
        std::cerr << mode << " failed (code " << static_cast<int>(received.error().code)
                  << ", native " << received.error().native << ")\n";
        return 1;
    }
    if (*received != text) {
        std::cerr << "Received different text\n";
        return 1;
    }
    std::cout << mode << " | " << *received << '\n';
}
