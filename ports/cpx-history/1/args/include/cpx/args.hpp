#pragma once

#include <cpx/result.hpp>
#include <functional>
#include <initializer_list>
#include <map>
#include <optional>
#include <string>
#include <string_view>
#include <vector>

namespace cpx::args {

enum class kind { flag, value, many };

struct option {
    std::string_view name;
    char alias = 0;
    kind type = kind::flag;
};

struct issue {
    int index = 0;             // argv index, or 0 for invalid declarations
    std::string_view message;  // static text, never includes an option value
};

class arguments {
    std::map<std::string, std::vector<std::string>, std::less<>> options_;
    std::vector<std::string> positional_;
    friend result<arguments> parse(int, const char* const*, std::initializer_list<option>, issue*);

public:
    bool has(std::string_view name) const { return options_.find(name) != options_.end(); }

    const std::vector<std::string>& values(std::string_view name) const {
        static const std::vector<std::string> empty;
        const auto it = options_.find(name);
        return it == options_.end() ? empty : it->second;
    }

    std::optional<std::string_view> get(std::string_view name) const {
        const auto& list = values(name);
        if (list.empty()) return std::nullopt;
        return list.back();
    }

    const std::vector<std::string>& positionals() const noexcept { return positional_; }
};

namespace detail {

constexpr bool letter(char c) noexcept {
    return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z');
}

inline bool valid(const option& opt) {
    if (opt.name.empty() || !letter(opt.name.front()) || (opt.alias && !letter(opt.alias)))
        return false;
    for (char c : opt.name)
        if (!letter(c) && !(c >= '0' && c <= '9') && c != '-' && c != '_') return false;
    return opt.type == kind::flag || opt.type == kind::value || opt.type == kind::many;
}

} // namespace detail

inline result<arguments> parse(int argc, const char* const* argv,
                               std::initializer_list<option> specs, issue* problem = nullptr) {
    if (problem) *problem = {};
    auto fail = [&](int i, std::string_view message) -> result<arguments> {
        if (problem) *problem = {i, message};
        return errc::invalid_argument;
    };
    if (argc < 0 || (argc && !argv)) return fail(0, "Invalid argument list");
    for (int i = 0; i < argc; ++i)
        if (!argv[i]) return fail(i, "Null argument");

    std::map<std::string_view, const option*> names;
    std::map<char, const option*> aliases;
    for (const auto& spec : specs) {
        if (!detail::valid(spec)) return fail(0, "Invalid option declaration");
        if (!names.emplace(spec.name, &spec).second ||
            (spec.alias && !aliases.emplace(spec.alias, &spec).second))
            return fail(0, "Duplicate option declaration");
    }

    arguments out;
    bool stopped = false;
    for (int i = 1; i < argc; ++i) {
        std::string_view token(argv[i]);
        if (stopped || token.size() < 2 || token.front() != '-') {
            out.positional_.emplace_back(token);
            continue;
        }
        if (token == "--") {
            stopped = true;
            continue;
        }
        const bool long_form = token[1] == '-';
        token.remove_prefix(long_form ? 2 : 1);
        while (!token.empty()) {
            const option* spec;
            if (long_form) {
                const auto split = token.find('=');
                const auto it = names.find(token.substr(0, split));
                if (it == names.end()) return fail(i, "Unknown option");
                spec = it->second;
                token = split == token.npos ? std::string_view{} : token.substr(split);
            } else {
                const auto it = aliases.find(token.front());
                if (it == aliases.end()) return fail(i, "Unknown short option");
                spec = it->second;
                token.remove_prefix(1);
            }
            auto entry = out.options_.try_emplace(std::string(spec->name));
            if (!entry.second && spec->type != kind::many) return fail(i, "Repeated option");
            if (spec->type == kind::flag) {
                if (long_form && !token.empty()) return fail(i, "Flag does not take a value");
                continue;
            }
            if (!token.empty()) {
                if (token.front() == '=') token.remove_prefix(1);
            } else {
                if (i + 1 == argc) return fail(i, "Missing option value");
                token = argv[i + 1];
                // Accept negative numbers. Use --key=-name for other leading dashes.
                if (token.size() > 1 && token[0] == '-' && !(token[1] >= '0' && token[1] <= '9'))
                    return fail(i, "Missing option value");
                ++i;
            }
            entry.first->second.emplace_back(token);
            break;
        }
    }
    return out;
}

} // namespace cpx::args
