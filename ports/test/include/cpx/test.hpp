#pragma once

#include <cpx/project.hpp>
#include <xxhash.h>
#include <memory>

namespace cpx::test {

namespace detail {
namespace files = std::filesystem;
using project::detail::temporary;

inline bool relative(const std::string& name) {
    if (name.empty() || name.find_first_of("\\:") != name.npos || name.find('\0') != name.npos) return false;
    auto path = files::u8path(name);
    if (path.has_root_path()) return false;
    for (const auto& part : path) if (part.empty() || part == "." || part == "..") return false;
    return true;
}

inline bool fixture(const files::path& dir, const std::string& name, const std::string& data) {
    if (!relative(name)) return false;
    auto path = dir / files::u8path(name);
    std::error_code ec;
    files::create_directories(path.parent_path(), ec);
    if (ec) return false;
    std::ofstream file(path, std::ios::binary);
    file.write(data.data(), data.size());
    file.close();
    return bool(file);
}

inline bool output(const files::path& dir, const std::string& name, std::string& data) {
    if (dir.empty() || !relative(name)) return false;
    std::error_code ec;
    auto file = dir;
    for (const auto& part : files::u8path(name)) {
        file /= part;
        if (files::is_symlink(files::symlink_status(file, ec)) || ec) return false;
    }
    return files::is_regular_file(file, ec) && !ec && project::detail::read_file(file, data);
}

struct record {
    std::string env;
    std::unique_ptr<temporary> temp = std::make_unique<temporary>();
    project::command result;
    int expected_exit = 0;
    bool denied = false;
    std::vector<std::string> failures;
    std::map<std::string, std::uint64_t> hashes;

    bool passed() const {
        if (!failures.empty()) return false;
        if (denied) return !result.child_exit && result.code() == "WASI_PERMISSION_DENIED";
        return result.child_exit && *result.child_exit == expected_exit;
    }
};
} // namespace detail

class suite {
    using strings = std::vector<std::string>;
    std::string target_;
    project::workspace project_;
    strings selected_{""};
    project::run_options options_;
    std::map<std::string, std::string> files_;
    std::vector<detail::record> records_;
    size_t start_ = 0;
    bool pending_ = true;

    project::command execute(detail::record& item) const {
        auto opt = options_;
        opt.environment = item.env;
        opt.directory = item.temp->path();
        if (opt.directory.empty()) return project::detail::failed("cannot create test workspace");
        for (auto& [name, data] : files_)
            if (!detail::fixture(opt.directory, name, data)) return project::detail::failed("invalid fixture: " + name);
        if (!opt.read.empty() || !opt.write.empty() || !opt.manage.empty() || !opt.allow_env.empty() || opt.max_threads) {
            auto meta = project_.metadata(item.env);
            if (!meta) return meta;
            auto triple = meta.data["environment"]["selection"]["settings"].value("target", "");
            if (triple.empty()) return project::detail::failed("missing environment target");
            for (auto grants : {&opt.read, &opt.write, &opt.manage}) {
                for (auto& [slot, name] : *grants) {
                    if (!detail::relative(name)) return project::detail::failed("invalid test directory: " + name);
                    auto dir = opt.directory / std::filesystem::u8path(name);
                    std::error_code ec;
                    std::filesystem::create_directories(dir, ec);
                    if (ec) return project::detail::failed("cannot create test directory: " + name);
                    name = project::detail::utf8(dir);
                }
            }
            // Native binaries use the temporary working directory directly.
            if (triple.compare(0, 6, "wasm32") != 0) {
                opt.read.clear(); opt.write.clear(); opt.manage.clear(); opt.allow_env.clear();
                opt.max_threads = 0;
            }
        }
        return project_.run(target_, opt);
    }

    template<class F>
    suite& check(F compare) {
        if (pending_) run();
        for (size_t i = start_; i < records_.size(); ++i) compare(records_[i]);
        return *this;
    }
    suite& change() { pending_ = true; return *this; }

public:
    explicit suite(std::string target, const std::string& root = ".", const std::string& executable = {})
        : target_(std::move(target)), project_(root, executable) {}
    suite& environments(strings names) { selected_ = std::move(names); return change(); }
    suite& environment(std::string name) { return environments({std::move(name)}); }
    suite& args(strings values) { options_.args = std::move(values); return change(); }
    suite& stdin_text(std::string data) { options_.input = std::move(data); return change(); }
    suite& max_threads(int n) { options_.max_threads = n; return change(); }
    suite& timeout(std::string time) { options_.timeout = std::move(time); return change(); }
    suite& file(const std::string& name, std::string contents) {
        files_[name] = std::move(contents);
        return change();
    }
    suite& allow_dir(const std::string& slot, const std::string& dir) {
        options_.read[slot] = dir; return change();
    }
    suite& allow_write_dir(const std::string& slot, const std::string& dir) {
        options_.write[slot] = dir; return change();
    }
    suite& allow_manage_dir(const std::string& slot, const std::string& dir) {
        options_.manage[slot] = dir; return change();
    }
    suite& allow_env(std::string name) {
        options_.allow_env.push_back(std::move(name)); return change();
    }
    suite& reset() { options_ = {}; files_.clear(); return change(); }

    suite& run() {
        // Assertions address only the latest matrix. Retain reports, not the
        // previous matrix's files, once a new run begins.
        for (size_t i = start_; i < records_.size(); ++i) records_[i].temp.reset();
        start_ = records_.size();
        pending_ = false;
        if (selected_.empty()) {
            records_.emplace_back().failures.push_back("empty environment matrix");
            return *this;
        }
        for (auto& name : selected_) {
            auto& item = records_.emplace_back();
            item.env = name;
            item.result = execute(item);
        }
        return *this;
    }
    suite& expect_exit(int code) {
        return check([&](auto& item) {
            item.expected_exit = code;
            if (!item.result.child_exit || *item.result.child_exit != code)
                item.failures.push_back("expected exit " + std::to_string(code));
        });
    }
    suite& expect_denied() {
        return check([](auto& item) {
            item.denied = true;
            if (item.result.child_exit || item.result.code() != "WASI_PERMISSION_DENIED")
                item.failures.push_back("expected WASI permission denial before launch");
        });
    }
    suite& expect_stdout(std::string_view text) {
        return check([&](auto& item) { if (item.result.out != text) item.failures.push_back("stdout differs"); });
    }
    suite& expect_stderr(std::string_view text) {
        return check([&](auto& item) { if (item.result.err != text) item.failures.push_back("stderr differs"); });
    }
    suite& compare_stdout() {
        return check([&](auto& item) {
            if (item.result.out != records_[start_].result.out) item.failures.push_back("stdout differs across environments");
        });
    }
    suite& expect_file(const std::string& name, std::string_view expected) {
        return check([&](auto& item) {
            std::string data;
            if (!detail::output(item.temp->path(), name, data) || data != expected)
                item.failures.push_back("missing or different file: " + name);
        });
    }
    suite& compare_file(const std::string& name) {
        std::optional<std::string> first;
        return check([&](auto& item) {
            std::string data;
            if (!detail::output(item.temp->path(), name, data)) {
                item.failures.push_back("cannot read file: " + name);
                return;
            }
            item.hashes[name] = XXH64(data.data(), data.size(), 0);
            if (!first) first = std::move(data);
            else if (*first != data) item.failures.push_back("file differs across environments: " + name);
        });
    }

    bool passed() const {
        return !pending_ && !records_.empty() &&
            std::all_of(records_.begin(), records_.end(), [](auto& item) { return item.passed(); });
    }
    int exit_code() const { return passed() ? 0 : 1; }
    project::json report() const {
        auto cases = project::json::array();
        for (auto& item : records_) {
            auto& r = item.result;
            project::json entry = {{"environment", item.env}, {"status", r.status}, {"code", r.code()},
                {"stdout", r.out}, {"stderr", r.err}, {"passed", item.passed()},
                {"failures", item.failures}, {"xxh64", item.hashes}};
            if (r.child_exit) entry["exit_code"] = *r.child_exit;
            cases.push_back(std::move(entry));
        }
        return {{"target", target_}, {"passed", passed()}, {"cases", std::move(cases)}};
    }
    std::string report_text() const {
        return report().dump(-1, ' ', false, project::json::error_handler_t::replace);
    }
};

} // namespace cpx::test
