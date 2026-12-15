#pragma once

#include <cpx/process.hpp>
#include <nlohmann/json.hpp>
#include <algorithm>
#include <climits>
#include <map>
#include <optional>
#include <set>
#include <string_view>

namespace cpx::project {

using json = nlohmann::json;

struct command {
    int status = -1;                    // cpx exit status
    std::optional<int> child_exit;      // set only when an application exited
    std::string out, err;
    json data, diagnostic;
    explicit operator bool() const { return status == 0; }
    std::string code() const {
        return diagnostic.is_object() ? diagnostic.value("code", "") : "";
    }
};

struct run_options {
    std::string environment;
    std::vector<std::string> args;
    std::string input;
    std::filesystem::path directory;
    std::map<std::string, std::string> read, write, manage;
    std::vector<std::string> allow_env;
    int max_threads = 0;
    std::string timeout;
};

class dependency {
    std::string id_, name_, version_;
    std::set<std::string> features_;
public:
    explicit dependency(const json& node) : id_(node.value("id", "")), name_(node.value("name", "")),
        version_(node.value("version", "")) {}
    const std::string& id() const { return id_; }
    const std::string& name() const { return name_; }
    const std::string& version() const { return version_; }
    const std::set<std::string>& features() const { return features_; }
    void merge_features(const json& node) {
        if (node.contains("features"))
            for (auto& f : node["features"]) features_.insert(f.get<std::string>());
    }
};

struct target {
    std::string package, name, kind, triple, profile;
};

namespace detail {
inline command failed(const std::string& message) {
    command c;
    c.err = message;
    return c;
}

inline bool selector(const std::string& text) {
    return text.empty() || (text.front() != '-' && text.find_first_not_of(
        "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-/") == text.npos);
}

inline std::string package_name(const json& graph) {
    for (auto& node : graph["nodes"])
        if (node["id"] == graph["root"]) return node.value("name", "");
    return graph.value("root", "");
}

// Application stderr may end without a newline. Only consume a complete
// trailing diagnostic emitted by the manager for this exact command.
inline void diagnostic(command& c, const std::string& name) {
    for (size_t pos = c.err.rfind('{'); pos != std::string::npos;) {
        if (c.err.compare(pos, 8, "{\"code\":") == 0 || c.err.compare(pos, 17, "{\"compatibility\":") == 0) {
            auto v = json::parse(c.err.begin() + pos, c.err.end(), nullptr, false);
            if (v.is_object() && v.value("command", "") == name && v.contains("code")) {
                c.diagnostic = std::move(v);
                if (name == "run" && (c.code() == "RUN_FAILED" || c.code() == "WASI_EXEC_FAILED") &&
                    c.diagnostic.contains("child_exit") && c.diagnostic["child_exit"].is_number_integer()) {
                    auto exit = c.diagnostic["child_exit"].get<std::int64_t>();
                    if (exit >= 0 && exit <= INT_MAX) c.child_exit = static_cast<int>(exit);
                    c.err.resize(pos);
                }
                return;
            }
        }
        if (!pos) break;
        pos = c.err.rfind('{', pos - 1);
    }
}
} // namespace detail

class workspace {
    using arguments = std::vector<std::string>;
    std::filesystem::path program_;
    std::string root_, environment_;
    command metadata_, last_test_;

    command call(arguments args, const std::string& env = {}, bool result_json = true,
                 const run_options* run = nullptr) const {
        if (root_.empty()) return detail::failed("invalid project path");
        const auto& selected = env.empty() && args.front() != "lock" && args.front() != "clean"
            ? environment_ : env;
        if (!detail::selector(selected)) return detail::failed("invalid environment name");
        args.insert(args.end(), {"--project", root_, "--diagnostic-format=json", "--quiet"});
        if (!selected.empty()) args.insert(args.end(), {"--env-name", selected});
        if (run && !run->args.empty()) {
            args.push_back("--");
            args.insert(args.end(), run->args.begin(), run->args.end());
        }
        command c;
        c.status = detail::invoke(program_, args, run ? run->directory : std::filesystem::path{},
                                  run ? run->input : std::string{}, c.out, c.err);
        if (c.status > 0) detail::diagnostic(c, args.front());
        if (c && run) c.child_exit = 0;
        if (result_json && (c || !c.out.empty())) {
            c.data = json::parse(c.out, nullptr, false);
            if (c && !c.data.is_object()) return detail::failed("invalid cpx JSON response");
        }
        return c;
    }

    command build_command(const std::string& env, const std::string& target, bool bundle) const {
        if (!detail::selector(target)) return detail::failed("invalid build target");
        arguments args{"build", "--frozen", "--json"};
        if (!target.empty()) args.push_back(target);
        if (bundle) args.insert(args.end(), {"--bundle", "--sbom"});
        return call(std::move(args), env);
    }

public:
    explicit workspace(const std::string& root, const std::string& executable = {},
                       const std::string& env = {}) : program_(detail::executable(executable)), environment_(env) {
        std::error_code ec;
        if (!root.empty() && root.find('\0') == root.npos) {
            auto path = std::filesystem::absolute(std::filesystem::u8path(root), ec);
            if (!ec) root_ = detail::utf8(path);
        }
        refresh();
    }
    bool refresh() {
        metadata_ = metadata();
        if (metadata_ && (metadata_.data.value("schema_version", 0) != 2 ||
                          !metadata_.data.contains("workspace") || !metadata_.data.contains("graphs")))
            metadata_ = detail::failed("expected cpx metadata format 2");
        return bool(metadata_);
    }
    explicit operator bool() const { return bool(metadata_); }
    const command& info() const { return metadata_; }
    command metadata(const std::string& env = {}) const {
        return call({"metadata", "--format-version", "2", "--offline"}, env);
    }
    std::string root() const {
        if (!*this) return root_;
        return metadata_.data["workspace"].value("root", root_);
    }
    arguments members() const {
        if (!*this) return {};
        return metadata_.data["workspace"].value("members", arguments{});
    }
    arguments environments() const {
        if (!*this) return {};
        return metadata_.data["workspace"].value("environments", arguments{});
    }
    std::vector<target> targets() const {
        std::vector<target> result;
        if (*this) for (auto& g : metadata_.data["graphs"]) {
            for (auto& p : g["packages"]) {
                if (p["id"] != g["root"]) continue;
                for (auto& t : p["targets"]) if (t["name"] == g["target_name"])
                    result.push_back({detail::package_name(g), t.value("name", ""), t.value("kind", ""),
                                      g.value("target", ""), g.value("profile", "")});
            }
        }
        return result;
    }
    std::vector<dependency> dependencies() const {
        std::map<std::string, dependency> unique;
        if (*this) for (auto& g : metadata_.data["graphs"]) {
            for (auto& n : g["nodes"]) if (n["id"] != g["root"]) {
                auto it = unique.try_emplace(n.value("id", ""), n).first;
                it->second.merge_features(n);
            }
        }
        std::vector<dependency> result;
        for (auto& item : unique) result.push_back(std::move(item.second));
        return result;
    }
    command tree(const std::string& name = {}) const {
        if (!detail::selector(name)) return detail::failed("invalid package name");
        arguments args{"tree", "--json", "--offline"};
        if (!name.empty()) args.push_back(name);
        return call(std::move(args));
    }
    std::vector<arguments> why(const std::string& name) const {
        std::vector<arguments> paths;
        if (name.empty() || !*this) return paths;
        auto matches = tree(name);
        if (matches) for (auto& g : matches.data["graphs"]) {
            std::string root = g.value("root", "");
            for (auto& graph : metadata_.data["graphs"])
                if (graph["root"] == root) { root = detail::package_name(graph); break; }
            for (auto& match : g["matches"]) {
                arguments path{root};
                for (auto& edge : match["path"]) path.push_back(edge.value("name", ""));
                paths.push_back(std::move(path));
            }
        }
        return paths;
    }

    command lock_check() const { return call({"lock", "--check", "--offline", "--json"}); }
    command lock_diff(bool upgrade = false) const {
        arguments args{"lock", "--dry-run", "--offline", "--json"};
        if (upgrade) args.push_back("--upgrade");
        auto preview = call(std::move(args));
        if (preview && !preview.data.value("dry_run", false)) return detail::failed("expected lock preview");
        return preview;
    }
    command diff() const { return lock_diff(); }
    command diff(const std::string& before, const std::string& after) const {
        auto a = metadata(before);
        if (!a) return a;
        auto b = metadata(after);
        if (!b) return b;
        auto snapshot = [](const json& doc) {
            json result = json::object();
            for (auto& g : doc["graphs"])
                result[g.value("root", "")][g.value("target_name", "")] =
                    {{"target", g["target"]}, {"profile", g["profile"]}, {"nodes", g["nodes"]}};
            return result;
        };
        command changes;
        changes.status = 0;
        changes.data = json::diff(snapshot(a.data), snapshot(b.data));
        changes.out = changes.data.dump();
        return changes;
    }

    command env_check(const std::string& env = {}) const {
        return call({"env", "check", "--offline", "--json"}, env);
    }
    command build(const std::string& env = {}, const std::string& target = {}) const {
        return build_command(env, target, false);
    }
    command bundle(const std::string& env = {}, const std::string& target = {}) const {
        return build_command(env, target, true);
    }
    command clean(bool dist = false) const {
        arguments args{"clean"};
        if (dist) args.push_back("--dist");
        return call(std::move(args), {}, false);
    }
    command test(const std::string& env = {}, const std::string& target = {}) {
        if (!detail::selector(target)) return last_test_ = detail::failed("invalid test target");
        arguments args{"test", "--json", "--frozen"};
        if (!target.empty()) args.push_back(target);
        return last_test_ = call(std::move(args), env);
    }
    json test_results() const {
        return last_test_.data.is_object() ? last_test_.data.value("tests", json::array()) : json::array();
    }

    command run(const std::string& target, const run_options& opt = {}) const {
        if (!detail::selector(target)) return detail::failed("invalid run target");
        arguments args{"run", "--frozen"};
        if (!target.empty()) args.push_back(target);
        if (opt.max_threads) args.insert(args.end(), {"--max-threads", std::to_string(opt.max_threads)});
        if (!opt.timeout.empty()) args.push_back("--timeout=" + opt.timeout);
        for (auto& [k, v] : opt.read) args.push_back("--allow-dir=" + k + "=" + v);
        for (auto& [k, v] : opt.write) args.push_back("--allow-write-dir=" + k + "=" + v);
        for (auto& [k, v] : opt.manage) args.push_back("--allow-manage-dir=" + k + "=" + v);
        for (auto& k : opt.allow_env) args.push_back("--allow-env=" + k);
        return call(std::move(args), opt.environment, false, &opt);
    }
};

inline workspace open(const std::string& root = ".", const std::string& executable = {},
                      const std::string& env = {}) {
    return workspace(root, executable, env);
}

} // namespace cpx::project
