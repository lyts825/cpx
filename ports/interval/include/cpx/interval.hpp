#pragma once

#include <cpx/algo.hpp>
#include <cpx/number.hpp>
#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <limits>
#include <memory>
#include <optional>
#include <utility>
#include <vector>

namespace cpx::interval {

// A copy shares all nodes. A write creates only a root-to-leaf path.
template<class T>
class persistent_array {
    struct node;
    using link = std::shared_ptr<const node>;
    struct node {
        link left, right;
        std::optional<T> value;
        explicit node(T x) : value(std::move(x)) {}
        node(link a, link b) : left(std::move(a)), right(std::move(b)) {}
    };

    link root_;
    std::size_t size_;

    persistent_array(link root, std::size_t n) : root_(std::move(root)), size_(n) {}

    static link build(const std::vector<T>& values, std::size_t l, std::size_t r) {
        if (l == r) return {};
        if (r - l == 1) return std::make_shared<node>(values[l]);
        const auto m = l + (r - l) / 2;
        return std::make_shared<node>(build(values, l, m), build(values, m, r));
    }

    static link replace(const link& p, std::size_t l, std::size_t r, std::size_t i, T&& value) {
        if (r - l == 1) return std::make_shared<node>(std::move(value));
        const auto m = l + (r - l) / 2;
        if (i < m)
            return std::make_shared<node>(replace(p->left, l, m, i, std::move(value)), p->right);
        return std::make_shared<node>(p->left, replace(p->right, m, r, i, std::move(value)));
    }

public:
    explicit persistent_array(const std::vector<T>& values)
        : root_(build(values, 0, values.size())), size_(values.size()) {}

    std::size_t size() const noexcept { return root_ ? size_ : 0; }

    result<T> get(std::size_t i) const {
        if (i >= size()) return errc::invalid_argument;
        std::size_t l = 0, r = size();
        auto p = root_.get();
        while (r - l > 1) {
            const auto m = l + (r - l) / 2;
            if (i < m) {
                r = m;
                p = p->left.get();
            } else {
                l = m;
                p = p->right.get();
            }
        }
        return *p->value;
    }

    result<persistent_array> set(std::size_t i, T value) const {
        if (i >= size()) return errc::invalid_argument;
        return persistent_array(replace(root_, 0, size(), i, std::move(value)), size());
    }
};

struct extremes {
    std::int64_t minimum, maximum;
};

class lazy_tree {
    using i64 = std::int64_t;
    using u64 = std::uint64_t;

    // A pending operation is either an assignment or a translation. A series
    // of valid translations can span more than INT64_MAX, so compose the
    // offsets modulo 2^64. Individual values are checked before each write.
    struct change { bool assign = false; u64 bits = 0; };
    struct node { extremes limits{}; change pending; };
    std::vector<node> nodes_;

    static change compose(change earlier, change later) {
        if (later.assign) return later;
        return {earlier.assign, earlier.bits + later.bits};
    }

    static i64 apply(i64 value, change op) {
        const u64 bits = op.assign ? op.bits : static_cast<u64>(value) + op.bits;
        if (bits <= static_cast<u64>((std::numeric_limits<i64>::max)())) return static_cast<i64>(bits);
        return -1 - static_cast<i64>(~bits);
    }

    static extremes combine(extremes a, extremes b) {
        return {(std::min)(a.minimum, b.minimum), (std::max)(a.maximum, b.maximum)};
    }

    // Preorder layout: the left subtree contains exactly 2 * (mid - l) - 1 nodes.
    struct segment {
        std::size_t id, l, r;
        std::size_t mid() const { return l + (r - l) / 2; }
        segment left() const { return {id + 1, l, mid()}; }
        segment right() const { return {id + 2 * (mid() - l), mid(), r}; }
    };

    void pull(segment s) {
        nodes_[s.id].limits = combine(nodes_[s.left().id].limits, nodes_[s.right().id].limits);
    }

    void build(segment s, const std::vector<i64>& data) {
        if (s.r - s.l == 1) {
            nodes_[s.id].limits = {data[s.l], data[s.l]};
            return;
        }
        build(s.left(), data);
        build(s.right(), data);
        pull(s);
    }

    void change_node(std::size_t id, change op) {
        auto& p = nodes_[id];
        p.limits = {apply(p.limits.minimum, op), apply(p.limits.maximum, op)};
        p.pending = compose(p.pending, op);
    }

    void update(segment s, std::size_t l, std::size_t r, change op) {
        if (l <= s.l && s.r <= r) {
            change_node(s.id, op);
            return;
        }
        auto& pending = nodes_[s.id].pending;
        if (pending.assign || pending.bits) {
            change_node(s.left().id, pending);
            change_node(s.right().id, pending);
            pending = {};
        }
        if (l < s.mid()) update(s.left(), l, r, op);
        if (r > s.mid()) update(s.right(), l, r, op);
        pull(s);
    }

    // Read-only queries carry the newer operations down, without pushing.
    extremes query(segment s, std::size_t l, std::size_t r, change later) const {
        const auto& p = nodes_[s.id];
        if (l <= s.l && s.r <= r)
            return {apply(p.limits.minimum, later), apply(p.limits.maximum, later)};
        auto op = compose(p.pending, later);
        if (r <= s.mid()) return query(s.left(), l, r, op);
        if (l >= s.mid()) return query(s.right(), l, r, op);
        return combine(query(s.left(), l, r, op), query(s.right(), l, r, op));
    }

    std::size_t first(segment s, std::size_t l, std::size_t r, i64 x, change later) const {
        const auto& p = nodes_[s.id];
        if (s.r <= l || r <= s.l || apply(p.limits.maximum, later) < x) return size();
        if (s.r - s.l == 1) return s.l;
        const auto op = compose(p.pending, later);
        auto at = first(s.left(), l, r, x, op);
        return at < size() ? at : first(s.right(), l, r, x, op);
    }

public:
    explicit lazy_tree(const std::vector<i64>& data) {
        if (data.empty()) return;
        nodes_.resize(data.size() * 2 - 1);
        build({0, 0, data.size()}, data);
    }

    std::size_t size() const noexcept { return (nodes_.size() + 1) / 2; }

    result<extremes> bounds(std::size_t first, std::size_t last) const {
        if (first >= last || last > size()) return errc::invalid_argument;
        return query({0, 0, size()}, first, last, {});
    }

    result<void> assign(std::size_t first, std::size_t last, i64 value) {
        if (first > last || last > size()) return errc::invalid_argument;
        if (first < last) update({0, 0, size()}, first, last, {true, static_cast<u64>(value)});
        return {};
    }

    result<void> add(std::size_t first, std::size_t last, i64 delta) {
        if (first > last || last > size()) return errc::invalid_argument;
        if (first == last || !delta) return {};
        const auto limits = query({0, 0, size()}, first, last, {});
        const auto worst = delta > 0 ? limits.maximum : limits.minimum;
        if (!number::checked_add(worst, delta)) return errc::too_large;
        update({0, 0, size()}, first, last, {false, static_cast<u64>(delta)});
        return {};
    }

    result<std::size_t> first_at_least(std::size_t l, std::size_t r, i64 threshold) const {
        if (l > r || r > size()) return errc::invalid_argument;
        if (l == r) return errc::not_found;
        auto index = first({0, 0, size()}, l, r, threshold, {});
        if (index == size()) return errc::not_found;
        return index;
    }
};

// Coordinate compression lets each level stably partition the next rank bit.
// At most ceil(log2(distinct values)) levels are needed.
template<class T, class Compare = std::less<>>
class wavelet_matrix {
    struct level {
        std::vector<std::size_t> zeros;
        std::size_t one(std::size_t pos) const { return zeros.back() + pos - zeros[pos]; }
    };
    Compare before_;
    std::vector<T> keys_;
    std::vector<level> levels_;
    std::size_t n_;

    std::size_t less(std::size_t l, std::size_t r, std::size_t rank) const {
        if (rank == keys_.size()) return r - l;
        std::size_t total = 0, bit = levels_.size();
        for (const auto& layer : levels_) {
            --bit;
            if ((rank >> bit) & 1) {
                total += layer.zeros[r] - layer.zeros[l];
                l = layer.one(l);
                r = layer.one(r);
            } else {
                l = layer.zeros[l];
                r = layer.zeros[r];
            }
        }
        return total;
    }

public:
    explicit wavelet_matrix(const std::vector<T>& data, Compare before = {})
        : before_(std::move(before)), n_(data.size()) {
        auto compressed = algo::compress(data, before_);
        keys_ = std::move(compressed.keys);
        if (keys_.size() < 2) return;
        std::vector<std::size_t> next(n_);
        unsigned bits = 0;
        for (auto k = keys_.size() - 1; k; k >>= 1) ++bits;
        while (bits) {
            const auto mask = std::size_t{1} << --bits;
            level layer;
            layer.zeros.resize(n_ + 1);
            for (std::size_t i = 0; i < n_; ++i)
                layer.zeros[i + 1] = layer.zeros[i] + !(compressed.ranks[i] & mask);
            auto low = std::size_t{0}, high = layer.zeros.back();
            for (auto v : compressed.ranks) next[(v & mask) ? high++ : low++] = v;
            compressed.ranks.swap(next);
            levels_.push_back(std::move(layer));
        }
    }

    std::size_t size() const noexcept { return keys_.empty() ? 0 : n_; }

    result<T> kth(std::size_t l, std::size_t r, std::size_t k) const {
        if (l > r || r > size() || k >= r - l) return errc::invalid_argument;
        std::size_t rank = 0;
        for (const auto& layer : levels_) {
            const auto count = layer.zeros[r] - layer.zeros[l];
            rank <<= 1;
            if (k < count) {
                l = layer.zeros[l];
                r = layer.zeros[r];
            } else {
                ++rank;
                k -= count;
                l = layer.one(l);
                r = layer.one(r);
            }
        }
        return keys_[rank];
    }

    result<std::size_t> count_less(std::size_t l, std::size_t r, const T& key) const {
        if (l > r || r > size()) return errc::invalid_argument;
        auto it = std::lower_bound(keys_.begin(), keys_.end(), key, before_);
        return less(l, r, static_cast<std::size_t>(it - keys_.begin()));
    }

    result<std::size_t> frequency(std::size_t l, std::size_t r, const T& key) const {
        if (l > r || r > size()) return errc::invalid_argument;
        auto it = std::lower_bound(keys_.begin(), keys_.end(), key, before_);
        if (it == keys_.end() || before_(key, *it)) return std::size_t{0};
        auto rank = static_cast<std::size_t>(it - keys_.begin());
        return less(l, r, rank + 1) - less(l, r, rank);
    }
};

} // namespace cpx::interval
