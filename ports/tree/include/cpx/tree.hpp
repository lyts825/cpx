#pragma once

#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <functional>
#include <memory>
#include <utility>
#include <vector>

namespace cpx::tree {

// An AVL tree augmented with subtree sizes. No copies of the key are needed.
template<class Key, class Compare = std::less<>>
class ordered_set {
    struct node;
    using link = std::unique_ptr<node>;
    struct node {
        Key key;
        link left, right;
        std::size_t count = 1;
        int height = 1;

        explicit node(Key value) : key(std::move(value)) {}
    };

    Compare before_;
    link root_;

    static std::size_t count(const link& p) { return p ? p->count : 0; }
    static int level(const link& p) { return p ? p->height : 0; }
    static int balance(const link& p) { return level(p->left) - level(p->right); }

    static void refresh(const link& p) {
        p->count = 1 + count(p->left) + count(p->right);
        p->height = 1 + (std::max)(level(p->left), level(p->right));
    }

    static void rotate_left(link& p) {
        auto pivot = std::move(p->right);
        p->right = std::move(pivot->left);
        refresh(p);
        pivot->left = std::move(p);
        refresh(pivot);
        p = std::move(pivot);
    }

    static void rotate_right(link& p) {
        auto pivot = std::move(p->left);
        p->left = std::move(pivot->right);
        refresh(p);
        pivot->right = std::move(p);
        refresh(pivot);
        p = std::move(pivot);
    }

    static void rebalance(link& p) {
        refresh(p);
        if (balance(p) > 1) {
            if (balance(p->left) < 0) rotate_left(p->left);
            rotate_right(p);
        } else if (balance(p) < -1) {
            if (balance(p->right) > 0) rotate_right(p->right);
            rotate_left(p);
        }
    }

    static link detach_first(link& p) {
        if (!p->left) {
            auto first = std::move(p);
            p = std::move(first->right);
            return first;
        }
        auto first = detach_first(p->left);
        rebalance(p);
        return first;
    }

    bool insert_at(link& p, Key& key) {
        if (!p) {
            p = std::make_unique<node>(std::move(key));
            return true;
        }
        const bool left = before_(key, p->key);
        if (!left && !before_(p->key, key)) return false;
        if (!insert_at(left ? p->left : p->right, key)) return false;
        rebalance(p);
        return true;
    }

    bool erase_at(link& p, const Key& key) {
        if (!p) return false;
        if (before_(key, p->key)) {
            if (!erase_at(p->left, key)) return false;
        } else if (before_(p->key, key)) {
            if (!erase_at(p->right, key)) return false;
        } else {
            auto removed = std::move(p);
            if (!removed->left || !removed->right) {
                p = std::move(removed->left ? removed->left : removed->right);
                return true;
            }
            p = detach_first(removed->right);
            p->left = std::move(removed->left);
            p->right = std::move(removed->right);
        }
        rebalance(p);
        return true;
    }

public:
    explicit ordered_set(Compare before = {}) : before_(std::move(before)) {}

    std::size_t size() const noexcept { return count(root_); }
    bool empty() const noexcept { return !root_; }
    int height() const noexcept { return level(root_); }

    bool insert(Key key) { return insert_at(root_, key); }
    bool erase(const Key& key) { return erase_at(root_, key); }
    void clear() noexcept { root_.reset(); }

    const Key* lower_bound(const Key& key) const {
        const Key* best = nullptr;
        for (auto p = root_.get(); p; ) {
            if (before_(p->key, key)) p = p->right.get();
            else {
                best = &p->key;
                p = p->left.get();
            }
        }
        return best;
    }

    bool contains(const Key& key) const {
        auto p = lower_bound(key);
        return p && !before_(key, *p);
    }

    // Number of keys strictly before key, including for a missing key.
    std::size_t rank(const Key& key) const {
        std::size_t index = 0;
        for (auto p = root_.get(); p; ) {
            if (before_(p->key, key)) {
                index += 1 + count(p->left);
                p = p->right.get();
            } else p = p->left.get();
        }
        return index;
    }

    const Key* select(std::size_t index) const {
        for (auto p = root_.get(); p; ) {
            const auto left = count(p->left);
            if (index == left) return &p->key;
            if (index < left) p = p->left.get();
            else {
                index -= left + 1;
                p = p->right.get();
            }
        }
        return nullptr;
    }
};

class ancestor_table {
    std::vector<std::size_t> depths_;
    std::vector<std::vector<std::size_t>> up_;
    std::size_t root_ = 0;
    ancestor_table() = default;

    std::size_t lift(std::size_t v, std::size_t steps) const {
        for (std::size_t i = 0; steps; steps >>= 1, ++i)
            if (steps & 1) v = up_[i][v];
        return v;
    }

public:
    // Each node has one parent. The unique root is its own parent.
    static result<ancestor_table> build(std::vector<std::size_t> parents) {
        const auto n = parents.size();
        if (!n) return errc::invalid_argument;
        ancestor_table out;
        out.depths_.resize(n);
        std::vector<std::vector<std::size_t>> children(n);
        std::vector<std::size_t> order;
        for (std::size_t v = 0; v < n; ++v) {
            const auto p = parents[v];
            if (p >= n) return errc::invalid_argument;
            if (v == p) order.push_back(v);
            else children[p].push_back(v);
        }
        if (order.size() != 1) return errc::invalid_data;
        out.root_ = order.front();
        for (std::size_t i = 0; i < order.size(); ++i) {
            const auto v = order[i];
            for (auto child : children[v]) {
                out.depths_[child] = out.depths_[v] + 1;
                order.push_back(child);
            }
        }
        if (order.size() != n) return errc::invalid_data;
        out.up_.push_back(std::move(parents));
        for (auto max_depth = out.depths_[order.back()]; max_depth > 1; max_depth >>= 1) {
            const auto& prev = out.up_.back();
            std::vector<std::size_t> next(n);
            for (std::size_t v = 0; v < n; ++v) next[v] = prev[prev[v]];
            out.up_.push_back(std::move(next));
        }
        return out;
    }

    std::size_t size() const noexcept { return depths_.size(); }
    std::size_t root() const noexcept { return root_; }

    result<std::size_t> depth(std::size_t v) const {
        if (v >= size()) return errc::invalid_argument;
        return depths_[v];
    }

    result<std::size_t> ancestor(std::size_t v, std::size_t steps) const {
        if (v >= size()) return errc::invalid_argument;
        if (steps > depths_[v]) return errc::not_found;
        return lift(v, steps);
    }

    result<std::size_t> lca(std::size_t a, std::size_t b) const {
        if (a >= size() || b >= size()) return errc::invalid_argument;
        if (depths_[a] < depths_[b]) std::swap(a, b);
        a = lift(a, depths_[a] - depths_[b]);
        if (a == b) return a;
        for (auto i = up_.size(); i > 0; --i) {
            const auto& row = up_[i - 1];
            if (row[a] != row[b]) {
                a = row[a];
                b = row[b];
            }
        }
        return up_[0][a];
    }

    result<std::size_t> distance(std::size_t a, std::size_t b) const {
        auto common = lca(a, b);
        if (!common) return common.error();
        return (depths_[a] - depths_[*common]) + (depths_[b] - depths_[*common]);
    }
};

} // namespace cpx::tree
