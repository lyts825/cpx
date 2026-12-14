#pragma once

#include <cpx/app.hpp>
#include <cpx/embed.hpp>
#include <cpx/fs.hpp>
#include <nlohmann/json.hpp>
#include <toml++/toml.hpp>
#include <cmath>
#include <cstdlib>
#include <limits>
#include <map>
#include <set>
#include <type_traits>

namespace cpx::config {

struct options {
    // Empty selections discover config/default and config/<profile> in the asset index.
    std::string defaults, profile;
    std::optional<fs::directory> directory;
    std::string file;
    std::map<std::string, std::string> environment; // key -> permitted variable
    int argc = 0;
    char** argv = nullptr;
};

namespace detail {
using json = nlohmann::json;

inline bool key_valid(std::string_view key) {
    return !key.empty() && key.front() != '.' && key.back() != '.' &&
           key.find("..") == key.npos && key.find_first_not_of(
               "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-.") == key.npos;
}

template<class T>
result<T> scalar(const json& v) {
    if constexpr (std::is_same_v<T, std::string>) {
        if (auto s = v.get_ptr<const std::string*>()) return *s;
    } else if constexpr (std::is_same_v<T, bool>) {
        if (v.is_boolean()) return v.get<bool>();
    } else if constexpr (std::is_integral_v<T>) {
        if (v.is_number_unsigned()) {
            const auto i = v.get<std::uint64_t>();
            if (i <= std::uint64_t(std::numeric_limits<T>::max())) return static_cast<T>(i);
        } else if (v.is_number_integer()) {
            const auto i = v.get<std::int64_t>();
            if constexpr (std::is_signed_v<T>) {
                if (i >= std::numeric_limits<T>::min() && i <= std::numeric_limits<T>::max())
                    return static_cast<T>(i);
            } else if (i >= 0 && std::uint64_t(i) <= std::numeric_limits<T>::max()) {
                return static_cast<T>(i);
            }
        }
    } else {
        static_assert(std::is_floating_point_v<T>, "expected string, boolean or number");
        if (v.is_number()) {
            const double number = v.get<double>();
            if (std::isfinite(number) && std::abs(number) <= std::numeric_limits<T>::max())
                return static_cast<T>(number);
        }
    }
    return errc::invalid_data;
}
} // namespace detail

class settings {
    using json = detail::json;
    struct entry {
        json value;
        std::string source;
        bool raw;
    };
    std::map<std::string, entry, std::less<>> values_;
    cpx::error failure_{errc::ok};
    std::string problem_;

    bool fail(cpx::error e, std::string where) {
        failure_ = e;
        problem_ = std::move(where);
        return false;
    }
    bool put(const std::string& key, json value, const std::string& source, bool raw = false) {
        if (!detail::key_valid(key) || !(value.is_string() || value.is_boolean() || value.is_number()) ||
            (value.is_number_float() && !std::isfinite(value.get<double>())))
            return fail({errc::invalid_data}, source + " " + key);
        values_.insert_or_assign(key, entry{std::move(value), source, raw});
        return true;
    }
    bool table(const toml::table& object, const std::string& prefix, const std::string& source) {
        for (const auto& [name, node] : object) {
            const auto key = prefix + std::string(name.str());
            if (!detail::key_valid(key) || name.str().find('.') != std::string_view::npos)
                return fail({errc::invalid_data}, source + " " + key);
            if (auto child = node.as_table()) {
                if (!table(*child, key + ".", source)) return false;
                continue;
            }
            json value;
            if (auto p = node.as_string()) value = p->get();
            else if (auto p = node.as_boolean()) value = p->get();
            else if (auto p = node.as_integer()) value = p->get();
            else if (auto p = node.as_floating_point()) value = p->get();
            if (!put(key, std::move(value), source)) return false;
        }
        return true;
    }
    bool object(const json& root, const std::string& prefix, const std::string& source) {
        if (!root.is_object()) return fail({errc::invalid_data}, source);
        for (auto it = root.begin(); it != root.end(); ++it) {
            auto key = prefix + it.key();
            if (!detail::key_valid(key) || it.key().find('.') != std::string::npos)
                return fail({errc::invalid_data}, source + " " + key);
            if (it->is_object()) {
                if (!object(*it, key + ".", source)) return false;
            } else if (!put(key, *it, source)) return false;
        }
        return true;
    }
    bool parse_json(const std::string& data, const std::string& source) {
        // Check keys before the JSON DOM could silently overwrite a duplicate.
        using event = json::parse_event_t;
        std::vector<std::set<std::string>> keys;
        bool valid = data.find('\0') == data.npos;
        auto check = [&](int depth, event kind, json& value) {
            if (!valid || depth > 64 || kind == event::array_start) return valid = false;
            if (kind == event::object_start) keys.emplace_back();
            if (kind == event::object_end) keys.pop_back();
            if (kind == event::key && !keys.back().insert(value.get<std::string>()).second)
                valid = false;
            return valid;
        };
        auto root = json::parse(data, check, false);
        if (!valid) return fail({errc::invalid_data}, source);
        return object(root, "", source);
    }
    bool parse(result<std::string> data, const std::string& source) {
        if (!data) return fail(data.error(), source);
        auto dot = source.rfind('.');
        if (dot == source.npos) return fail({errc::invalid_argument}, source);
        if (source.compare(dot, source.npos, ".json") == 0)
            return parse_json(*data, source);
        if (source.compare(dot, source.npos, ".toml") != 0)
            return fail({errc::invalid_argument}, source);
#if TOML_EXCEPTIONS
        try {
            return table(toml::parse(*data), "", source);
        } catch (const toml::parse_error&) {
            return fail({errc::invalid_data}, source);
        }
#else
        auto doc = toml::parse(*data);
        if (!doc) return fail({errc::invalid_data}, source);
        return table(doc.table(), "", source);
#endif
    }
    bool asset(std::string name, const std::string& base) {
        if (name.empty()) {
            for (const char* ext : {".toml", ".json"}) {
                if (!embed::find(base + ext)) continue;
                if (!name.empty()) return fail({errc::invalid_data}, "embed:" + base);
                name = base + ext;
            }
        }
        return name.empty() || parse(embed::text(name), "embed:" + name);
    }
    void read(const options& opt) {
        if (!asset(opt.defaults, "config/default") ||
            !asset(opt.profile, "config/" + std::string(app::current().profile()))) return;
        if (!opt.file.empty()) {
            if (!opt.directory) {
                fail({errc::invalid_argument}, "file:" + opt.file);
                return;
            }
            if (!parse(opt.directory->read_text(opt.file), "file:" + opt.file)) return;
        }
        for (const auto& [key, name] : opt.environment) {
            if (!detail::key_valid(key) || name.empty() || name.find('=') != name.npos ||
                name.find('\0') != name.npos) {
                fail({errc::invalid_argument}, "env:" + name);
                return;
            }
            if (auto value = std::getenv(name.c_str()))
                if (!put(key, value, "env:" + name, true)) return;
        }
        if (opt.argc < 0 || (opt.argc && !opt.argv)) {
            fail({errc::invalid_argument}, "argv");
            return;
        }
        for (int i = 1; i < opt.argc; ++i) {
            std::string arg(opt.argv[i]);
            if (arg == "--") break;
            if (arg == "--set" && i + 1 < opt.argc) arg = opt.argv[++i];
            else if (arg.compare(0, 6, "--set=") == 0) arg.erase(0, 6);
            else if (arg != "--set") continue;
            auto eq = arg.find('=');
            if (eq == arg.npos || !detail::key_valid(arg.substr(0, eq))) {
                fail({errc::invalid_argument}, "argv --set");
                return;
            }
            if (!put(arg.substr(0, eq), arg.substr(eq + 1), "argv", true)) return;
        }
    }
public:
    explicit settings(const options& opt) { read(opt); }
    explicit operator bool() const { return failure_.code == errc::ok; }
    cpx::error error() const { return failure_; }
    const std::string& problem() const { return problem_; }
    std::string_view source(std::string_view key) const {
        auto it = values_.find(key);
        if (it == values_.end()) return {};
        return it->second.source;
    }
    template<class T>
    result<T> require(std::string_view key) const {
        if (!*this) return failure_;
        if (!detail::key_valid(key)) return errc::invalid_argument;
        auto it = values_.find(key);
        if (it == values_.end()) return errc::not_found;
        auto& e = it->second;
        if (e.raw && !std::is_same_v<T, std::string>) {
            auto& text = e.value.get_ref<const std::string&>();
            if (text.find_first_of("[{\"") != text.npos) return errc::invalid_data;
            return detail::scalar<T>(json::parse(text, nullptr, false));
        }
        return detail::scalar<T>(e.value);
    }
    template<class T>
    result<T> get(std::string_view key) const { return require<T>(key); }
    template<class T>
    result<T> get(std::string_view key, T fallback) const {
        auto value = require<T>(key);
        if (*this && value.error().code == errc::not_found) return fallback;
        return value;
    }
};

inline settings load(const options& opt = {}) { return settings(opt); }
inline settings load(int argc, char** argv, options opt = {}) {
    opt.argc = argc;
    opt.argv = argv;
    return load(opt);
}

} // namespace cpx::config
