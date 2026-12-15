#pragma once

#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <map>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

namespace cpx::match {

// Strings are byte sequences. Offsets and lengths use the same units as
// std::string_view::substr, including for UTF-8 and embedded NULs.
inline std::vector<std::size_t> prefix_table(std::string_view pattern) {
    std::vector<std::size_t> prefix(pattern.size());
    for (std::size_t i = 1; i < pattern.size(); ++i) {
        auto k = prefix[i - 1];
        while (k && pattern[k] != pattern[i]) k = prefix[k - 1];
        if (pattern[k] == pattern[i]) ++k;
        prefix[i] = k;
    }
    return prefix;
}

inline constexpr std::size_t default_hit_limit = 1'000'000;

// KMP, including overlapping matches.
inline result<std::vector<std::size_t>> find_all(std::string_view text, std::string_view pattern,
                                                 std::size_t limit = default_hit_limit) {
    if (pattern.empty()) return errc::invalid_argument;
    std::vector<std::size_t> out;
    if (pattern.size() > text.size()) return out;
    const auto prefix = prefix_table(pattern);
    std::size_t k = 0;
    for (std::size_t i = 0; i < text.size(); ++i) {
        while (k && text[i] != pattern[k]) k = prefix[k - 1];
        if (text[i] == pattern[k]) ++k;
        if (k == pattern.size()) {
            if (out.size() == limit) return errc::too_large;
            out.push_back(i + 1 - k);
            k = prefix[k - 1];
        }
    }
    return out;
}

inline std::vector<std::size_t> z_values(std::string_view text) {
    const auto n = text.size();
    std::vector<std::size_t> z(n);
    if (n) z[0] = n;
    std::size_t left = 0, right = 0;
    for (std::size_t i = 1; i < n; ++i) {
        if (i < right) z[i] = (std::min)(z[i - left], right - i);
        while (z[i] < n - i && text[z[i]] == text[i + z[i]]) ++z[i];
        if (i + z[i] > right) {
            left = i;
            right = i + z[i];
        }
    }
    return z;
}

struct span {
    std::size_t start = 0, length = 0;
};

// Manacher's algorithm, treating odd and even centers separately. Ties go left.
inline span longest_palindrome(std::string_view text) {
    const auto n = text.size();
    std::vector<std::size_t> radius(n);
    span best;
    for (std::size_t odd = 0; odd <= 1; ++odd) {
        std::size_t left = 0, right = 0;
        for (std::size_t i = 0; i < n; ++i) {
            auto k = odd;
            if (i < right) {
                const auto mirror = left + (right - i) - odd;
                k = (std::min)(radius[mirror], right - i);
            }
            while (k < n - i && k < i + odd && text[i + odd - 1 - k] == text[i + k]) ++k;
            radius[i] = k;
            const auto start = i + odd - k;
            const auto length = 2 * k - odd;
            if (length > best.length || (length == best.length && start < best.start))
                best = {start, length};
            if (i + k > right) {
                left = start;
                right = i + k;
            }
        }
    }
    return best;
}

class trie {
    using branches = std::map<unsigned char, std::size_t>;
    struct node {
        branches next;
        std::size_t count = 0;
        bool terminal = false;
    };
    std::vector<node> nodes_;
    std::vector<std::size_t> free_;

    std::size_t locate(std::string_view key) const {
        if (nodes_.empty()) return 0;
        std::size_t v = 0;
        for (unsigned char c : key) {
            auto it = nodes_[v].next.find(c);
            if (it == nodes_[v].next.end()) return nodes_.size();
            v = it->second;
        }
        return v;
    }

    std::size_t allocate() {
        if (free_.empty()) {
            nodes_.emplace_back();
            return nodes_.size() - 1;
        }
        auto id = free_.back();
        free_.pop_back();
        return id;
    }

public:
    std::size_t size() const noexcept { return nodes_.empty() ? 0 : nodes_[0].count; }
    bool empty() const noexcept { return size() == 0; }

    bool contains(std::string_view key) const {
        auto v = locate(key);
        return v < nodes_.size() && nodes_[v].terminal;
    }

    std::size_t prefix_count(std::string_view prefix) const {
        auto v = locate(prefix);
        return v < nodes_.size() ? nodes_[v].count : 0;
    }

    bool insert(std::string_view key) {
        if (nodes_.empty()) nodes_.emplace_back();
        std::vector<std::size_t> path{0};
        for (unsigned char c : key) {
            auto v = path.back();
            auto it = nodes_[v].next.find(c);
            if (it != nodes_[v].next.end()) path.push_back(it->second);
            else {
                auto child = allocate();
                nodes_[v].next.emplace(c, child);
                path.push_back(child);
            }
        }
        auto& leaf = nodes_[path.back()];
        if (leaf.terminal) return false;
        leaf.terminal = true;
        for (auto v : path) ++nodes_[v].count;
        return true;
    }

    bool erase(std::string_view key) {
        if (empty()) return false;
        std::vector<std::size_t> path{0};
        for (unsigned char c : key) {
            const auto& row = nodes_[path.back()].next;
            auto it = row.find(c);
            if (it == row.end()) return false;
            path.push_back(it->second);
        }
        auto& leaf = nodes_[path.back()];
        if (!leaf.terminal) return false;
        leaf.terminal = false;
        for (auto v : path) --nodes_[v].count;
        for (auto i = key.size(); i && !nodes_[path[i]].count; --i) {
            nodes_[path[i - 1]].next.erase(static_cast<unsigned char>(key[i - 1]));
            free_.push_back(path[i]);
        }
        return true;
    }

    // Iterate explicitly so a very long key does not consume the call stack.
    std::vector<std::string> suggest(std::string_view prefix, std::size_t limit = 10) const {
        std::vector<std::string> out;
        auto root = locate(prefix);
        if (root == nodes_.size() || !limit) return out;
        std::string key(prefix);
        struct frame { std::size_t id; branches::const_iterator next; };
        std::vector<frame> stack{{root, nodes_[root].next.begin()}};
        if (nodes_[root].terminal) out.push_back(key);
        while (!stack.empty() && out.size() < limit) {
            auto& f = stack.back();
            if (f.next == nodes_[f.id].next.end()) {
                stack.pop_back();
                if (!stack.empty()) key.pop_back();
                continue;
            }
            auto [c, v] = *f.next++;
            key.push_back(static_cast<char>(c));
            if (nodes_[v].terminal) out.push_back(key);
            stack.push_back({v, nodes_[v].next.begin()});
        }
        return out;
    }
};

struct hit {
    std::size_t pattern, offset;
};

class multi_pattern {
    struct node {
        std::map<unsigned char, std::size_t> next;
        std::vector<std::size_t> ids;
        std::size_t fail = 0, output = 0;
    };
    std::vector<node> nodes_;
    std::vector<std::size_t> lengths_;
    multi_pattern() = default;

    std::size_t step(std::size_t v, unsigned char c) const {
        for (;;) {
            const auto& row = nodes_[v].next;
            auto it = row.find(c);
            if (it != row.end()) return it->second;
            if (v == 0) return 0;
            v = nodes_[v].fail;
        }
    }

public:
    // Aho-Corasick. Keep one output link per node instead of copying all
    // suffixes to each state. Duplicate patterns retain distinct input IDs.
    static result<multi_pattern> build(const std::vector<std::string>& patterns) {
        multi_pattern out;
        auto& nodes = out.nodes_;
        nodes.emplace_back();
        for (const auto& pattern : patterns) {
            if (pattern.empty()) return errc::invalid_argument;
            std::size_t v = 0;
            for (unsigned char c : pattern) {
                const auto [it, added] = nodes[v].next.emplace(c, nodes.size());
                v = it->second;
                if (added) nodes.emplace_back();
            }
            nodes[v].ids.push_back(out.lengths_.size());
            out.lengths_.push_back(pattern.size());
        }
        std::vector<std::size_t> queue;
        for (const auto& entry : nodes.front().next) queue.push_back(entry.second);
        for (std::size_t i = 0; i < queue.size(); ++i) {
            const auto parent = queue[i];
            for (const auto& [c, v] : nodes[parent].next) {
                const auto fail = out.step(nodes[parent].fail, c);
                nodes[v].fail = fail;
                nodes[v].output = nodes[fail].ids.empty() ? nodes[fail].output : fail;
                queue.push_back(v);
            }
        }
        return out;
    }

    std::size_t size() const noexcept { return lengths_.size(); }

    result<std::vector<hit>> search(std::string_view text,
                                    std::size_t limit = default_hit_limit) const {
        std::vector<hit> matches;
        if (nodes_.empty()) return matches;
        std::size_t state = 0;
        for (std::size_t i = 0; i < text.size(); ++i) {
            state = step(state, static_cast<unsigned char>(text[i]));
            for (auto v = state; v; v = nodes_[v].output) {
                for (auto id : nodes_[v].ids) {
                    if (matches.size() == limit) return errc::too_large;
                    matches.push_back({id, i + 1 - lengths_[id]});
                }
            }
        }
        return matches;
    }
};

} // namespace cpx::match
