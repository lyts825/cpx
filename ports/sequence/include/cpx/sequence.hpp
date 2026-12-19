#pragma once

#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <memory>
#include <utility>
#include <vector>

namespace cpx::sequence {

// Implicit AVL tree. Subtree sizes are the keys. Reversal swaps the two
// children now and defers reversing each child until a structural change.
template<class T>
class indexed_sequence {
    struct node;
    using link = std::unique_ptr<node>;
    struct node {
        T value;
        link left, right;
        std::size_t count = 1;
        int height = 1;
        bool reversed = false;
        explicit node(T value) : value(std::move(value)) {}
    };
    link root_;

    static std::size_t size_of(const link& p) { return p ? p->count : 0; }
    static int height(const link& p) { return p ? p->height : 0; }
    static void refresh(const link& p) {
        p->count = size_of(p->left) + size_of(p->right) + 1;
        p->height = (std::max)(height(p->left), height(p->right)) + 1;
    }
    static void flip(const link& p) {
        if (!p) return;
        p->left.swap(p->right);
        p->reversed = !p->reversed;
    }
    static void push(const link& p) {
        if (!p->reversed) return;
        flip(p->left);
        flip(p->right);
        p->reversed = false;
    }

    static void rotate_left(link& p) {
        auto top = std::move(p->right);
        push(top);
        p->right = std::move(top->left);
        refresh(p);
        top->left = std::move(p);
        refresh(top);
        p = std::move(top);
    }
    static void rotate_right(link& p) {
        auto top = std::move(p->left);
        push(top);
        p->left = std::move(top->right);
        refresh(p);
        top->right = std::move(p);
        refresh(top);
        p = std::move(top);
    }
    static void balance(link& p) {
        refresh(p);
        if (height(p->left) > height(p->right) + 1) {
            push(p->left);
            if (height(p->left->left) < height(p->left->right)) rotate_left(p->left);
            rotate_right(p);
        } else if (height(p->right) > height(p->left) + 1) {
            push(p->right);
            if (height(p->right->left) > height(p->right->right)) rotate_right(p->right);
            rotate_left(p);
        }
    }

    // Descend the taller spine until the two subtrees fit under the pivot.
    static link join(link a, link pivot, link b) {
        if (height(a) > height(b) + 1) {
            push(a);
            a->right = join(std::move(a->right), std::move(pivot), std::move(b));
            balance(a);
            return a;
        }
        if (height(b) > height(a) + 1) {
            push(b);
            b->left = join(std::move(a), std::move(pivot), std::move(b->left));
            balance(b);
            return b;
        }
        // A singleton split from a reversed run may still carry its flag.
        // Its new children belong to the joined sequence, not that run.
        pivot->reversed = false;
        pivot->left = std::move(a);
        pivot->right = std::move(b);
        refresh(pivot);
        return pivot;
    }
    static std::pair<link, link> split(link p, std::size_t n) {
        if (!n) return {nullptr, std::move(p)};
        if (n == size_of(p)) return {std::move(p), nullptr};
        push(p);
        auto a = std::move(p->left), b = std::move(p->right);
        if (n <= size_of(a)) {
            auto parts = split(std::move(a), n);
            return {std::move(parts.first), join(std::move(parts.second), std::move(p), std::move(b))};
        }
        auto parts = split(std::move(b), n - size_of(a) - 1);
        return {join(std::move(a), std::move(p), std::move(parts.first)), std::move(parts.second)};
    }
    static link concat(link a, link b) {
        if (!a) return b;
        if (!b) return a;
        auto parts = split(std::move(b), 1);
        return join(std::move(a), std::move(parts.first), std::move(parts.second));
    }
    static link build(std::vector<T>& data, std::size_t l, std::size_t r) {
        if (l == r) return {};
        const auto mid = l + (r - l) / 2;
        auto p = std::make_unique<node>(std::move(data[mid]));
        p->left = build(data, l, mid);
        p->right = build(data, mid + 1, r);
        refresh(p);
        return p;
    }
    link cut(std::size_t l, std::size_t r) {
        auto a = split(std::move(root_), l);
        auto b = split(std::move(a.second), r - l);
        root_ = concat(std::move(a.first), std::move(b.second));
        return std::move(b.first);
    }
    void paste(std::size_t pos, link part) {
        auto sides = split(std::move(root_), pos);
        root_ = concat(concat(std::move(sides.first), std::move(part)), std::move(sides.second));
    }
    template<class Visit>
    static void traverse(const node* p, bool backwards, Visit& visit) {
        if (!p) return;
        const bool next = backwards != p->reversed;
        traverse((backwards ? p->right : p->left).get(), next, visit);
        visit(p->value);
        traverse((backwards ? p->left : p->right).get(), next, visit);
    }

public:
    indexed_sequence() = default;
    explicit indexed_sequence(std::vector<T> data) : root_(build(data, 0, data.size())) {}
    std::size_t size() const noexcept { return size_of(root_); }
    bool empty() const noexcept { return !root_; }

    const T* at(std::size_t i) const {
        const node* p = root_.get();
        bool backwards = false;
        while (p) {
            const auto& first = backwards ? p->right : p->left;
            const auto& last = backwards ? p->left : p->right;
            const auto n = size_of(first);
            if (i == n) return std::addressof(p->value);
            backwards = backwards != p->reversed;
            if (i < n) p = first.get();
            else {
                i -= n + 1;
                p = last.get();
            }
        }
        return nullptr;
    }
    result<void> insert(std::size_t pos, T value) {
        if (pos > size()) return errc::invalid_argument;
        auto p = std::make_unique<node>(std::move(value));
        auto sides = split(std::move(root_), pos);
        root_ = join(std::move(sides.first), std::move(p), std::move(sides.second));
        return {};
    }
    result<T> erase(std::size_t pos) {
        if (pos >= size()) return errc::invalid_argument;
        auto p = cut(pos, pos + 1);
        return std::move(p->value);
    }
    result<void> reverse(std::size_t l, std::size_t r) {
        if (l > r || r > size()) return errc::invalid_argument;
        if (r - l > 1) {
            auto part = cut(l, r);
            flip(part);
            paste(l, std::move(part));
        }
        return {};
    }
    // Destination indexes the remaining sequence after removing [l, r).
    result<void> splice(std::size_t l, std::size_t r, std::size_t dest) {
        if (l > r || r > size() || dest > size() - (r - l)) return errc::invalid_argument;
        if (l != r && dest != l) paste(dest, cut(l, r));
        return {};
    }
    result<indexed_sequence> split_off(std::size_t pos) {
        if (pos > size()) return errc::invalid_argument;
        auto parts = split(std::move(root_), pos);
        root_ = std::move(parts.first);
        indexed_sequence rest;
        rest.root_ = std::move(parts.second);
        return rest;
    }
    result<void> append(indexed_sequence&& other) {
        if (this == &other) return errc::invalid_argument;
        root_ = concat(std::move(root_), std::move(other.root_));
        return {};
    }
    template<class Visit>
    void for_each(Visit visit) const { traverse(root_.get(), false, visit); }

    std::vector<T> values() const {
        std::vector<T> out;
        out.reserve(size());
        for_each([&](const T& v) { out.push_back(v); });
        return out;
    }
};

} // namespace cpx::sequence
