#pragma once

#include <cpx/result.hpp>
#include <cstddef>
#include <functional>
#include <iterator>
#include <memory>
#include <numeric>
#include <optional>
#include <set>
#include <utility>
#include <vector>

namespace cpx::collections {

template<class T, class Compare = std::less<>>
class min_stack {
    struct entry {
        T value;
        std::size_t best;
    };
    std::vector<entry> items_;
    Compare before_;

public:
    explicit min_stack(Compare before = {}) : before_(std::move(before)) {}

    bool empty() const noexcept { return items_.empty(); }
    std::size_t size() const noexcept { return items_.size(); }

    const T* top() const {
        return empty() ? nullptr : std::addressof(items_.back().value);
    }

    const T* minimum() const {
        return empty() ? nullptr : std::addressof(items_[items_.back().best].value);
    }

    void push(T value) {
        auto best = size();
        if (!empty() && !before_(value, *minimum())) best = items_.back().best;
        items_.push_back({std::move(value), best});
    }

    std::optional<T> pop() {
        if (empty()) return std::nullopt;
        T value = std::move(items_.back().value);
        items_.pop_back();
        return value;
    }
};

// Two stacks with opposite fold directions. Combine must be associative,
// but need not commute or have an identity. T is copyable.
template<class T, class Combine>
class fold_queue {
    struct entry { T value, aggregate; };
    std::vector<entry> incoming_, outgoing_;
    Combine combine_;

    void prepare() {
        if (!outgoing_.empty() || incoming_.empty()) return;
        std::vector<entry> pending;
        pending.reserve(incoming_.size());
        for (auto it = incoming_.rbegin(); it != incoming_.rend(); ++it) {
            const auto& x = it->value;
            auto aggregate = pending.empty() ? x : combine_(x, pending.back().aggregate);
            pending.push_back({x, std::move(aggregate)});
        }
        outgoing_.swap(pending);
        incoming_.clear();
    }

public:
    explicit fold_queue(Combine combine = {}) : combine_(std::move(combine)) {}

    std::size_t size() const noexcept { return incoming_.size() + outgoing_.size(); }
    bool empty() const noexcept { return incoming_.empty() && outgoing_.empty(); }

    void push(T value) {
        auto aggregate = incoming_.empty() ? value : combine_(incoming_.back().aggregate, value);
        incoming_.push_back({std::move(value), std::move(aggregate)});
    }

    const T* front() const {
        if (!outgoing_.empty()) return std::addressof(outgoing_.back().value);
        return incoming_.empty() ? nullptr : std::addressof(incoming_.front().value);
    }

    std::optional<T> pop() {
        prepare();
        if (outgoing_.empty()) return std::nullopt;
        T value = std::move(outgoing_.back().value);
        outgoing_.pop_back();
        return value;
    }

    std::optional<T> fold() const {
        if (empty()) return std::nullopt;
        if (outgoing_.empty()) return incoming_.back().aggregate;
        if (incoming_.empty()) return outgoing_.back().aggregate;
        return combine_(outgoing_.back().aggregate, incoming_.back().aggregate);
    }
};

// Maintain two sorted halves. Reporting the two middle values separately
// works for nonnumeric keys and avoids overflow for large integer keys.
template<class T, class Compare = std::less<>>
class median_set {
    using half = std::multiset<T, Compare>;
    half lower_, upper_;

    void balance() {
        if (lower_.size() > upper_.size() + 1)
            upper_.insert(lower_.extract(std::prev(lower_.end())));
        else if (lower_.size() < upper_.size())
            lower_.insert(upper_.extract(upper_.begin()));
    }

public:
    explicit median_set(Compare before = {}) : lower_(before), upper_(before) {}
    std::size_t size() const noexcept { return lower_.size() + upper_.size(); }
    bool empty() const noexcept { return lower_.empty(); }

    const T* lower_median() const {
        return empty() ? nullptr : std::addressof(*lower_.rbegin());
    }

    const T* upper_median() const {
        if (empty() || lower_.size() != upper_.size()) return lower_median();
        return std::addressof(*upper_.begin());
    }

    void insert(T value) {
        if (empty() || lower_.key_comp()(value, *lower_.rbegin())) lower_.insert(std::move(value));
        else upper_.insert(std::move(value));
        balance();
    }

    bool erase_one(const T& key) {
        auto it = lower_.find(key);
        if (it != lower_.end()) lower_.erase(it);
        else {
            auto other = upper_.find(key);
            if (other == upper_.end()) return false;
            upper_.erase(other);
        }
        balance();
        return true;
    }
};

// A snapshot is a depth in this set's current history. Only successful
// merges add a record. Union by size keeps paths short without compression.
class rollback_dsu {
    struct change { std::size_t child, parent; };
    std::vector<std::size_t> parent_, sizes_;
    std::vector<change> history_;

    std::size_t root(std::size_t v) const {
        while (parent_[v] != v) v = parent_[v];
        return v;
    }

public:
    explicit rollback_dsu(std::size_t n) : parent_(n), sizes_(n, 1) {
        std::iota(parent_.begin(), parent_.end(), std::size_t{0});
    }

    std::size_t size() const noexcept { return parent_.size(); }
    std::size_t components() const noexcept { return size() - history_.size(); }
    std::size_t snapshot() const noexcept { return history_.size(); }

    result<std::size_t> find(std::size_t v) const {
        if (v >= size()) return errc::invalid_argument;
        return root(v);
    }

    result<std::size_t> component_size(std::size_t v) const {
        if (v >= size()) return errc::invalid_argument;
        return sizes_[root(v)];
    }

    result<bool> connected(std::size_t a, std::size_t b) const {
        if (a >= size() || b >= size()) return errc::invalid_argument;
        return root(a) == root(b);
    }

    result<bool> unite(std::size_t a, std::size_t b) {
        if (a >= size() || b >= size()) return errc::invalid_argument;
        a = root(a);
        b = root(b);
        if (a == b) return false;
        if (sizes_[a] < sizes_[b]) std::swap(a, b);
        history_.push_back({b, a});
        parent_[b] = a;
        sizes_[a] += sizes_[b];
        return true;
    }

    bool undo() {
        if (history_.empty()) return false;
        const auto last = history_.back();
        history_.pop_back();
        parent_[last.child] = last.child;
        sizes_[last.parent] -= sizes_[last.child];
        return true;
    }

    result<void> rollback(std::size_t depth) {
        if (depth > snapshot()) return errc::invalid_argument;
        while (snapshot() > depth) undo();
        return {};
    }
};

} // namespace cpx::collections
