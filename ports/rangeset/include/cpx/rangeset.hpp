#pragma once

#include <cpx/result.hpp>
#include <algorithm>
#include <cstdint>
#include <iterator>
#include <map>
#include <utility>
#include <vector>

namespace cpx::rangeset {

// A canonical union of half-open intervals. Touching intervals share a run.
// Unsigned subtraction represents even [INT64_MIN, INT64_MAX) exactly.
class interval_set {
public:
    using coordinate = std::int64_t;
    using span = std::pair<coordinate, coordinate>;
    using runs = std::map<coordinate, coordinate>;

private:
    runs data_;
    static std::uint64_t length(coordinate l, coordinate r) {
        return static_cast<std::uint64_t>(r) - static_cast<std::uint64_t>(l);
    }
    template<class Map>
    static auto first(Map& data, coordinate l) {
        auto it = data.lower_bound(l);
        if (it != data.begin() && std::prev(it)->second > l) --it;
        return it;
    }
    template<class Visit>
    void visit_gaps(coordinate l, coordinate r, Visit visit) const {
        for (auto it = first(data_, l); it != data_.end() && it->first < r; ++it) {
            if (l < it->first && !visit(l, it->first)) return;
            l = it->second;
        }
        if (l < r) visit(l, r);
    }

public:
    const runs& segments() const noexcept { return data_; }
    bool empty() const noexcept { return data_.empty(); }
    void clear() { data_.clear(); }

    std::uint64_t covered() const {
        std::uint64_t sum = 0;
        for (auto [l, r] : data_) sum += length(l, r);
        return sum;
    }
    bool contains(coordinate x) const {
        auto it = data_.upper_bound(x);
        return it != data_.begin() && std::prev(it)->second > x;
    }
    result<bool> covers(coordinate l, coordinate r) const {
        if (l > r) return errc::invalid_argument;
        if (l == r) return true;
        auto it = data_.upper_bound(l);
        return it != data_.begin() && std::prev(it)->second >= r;
    }

    // Return the length newly covered or uncovered, respectively.
    result<std::uint64_t> add(coordinate l, coordinate r) {
        if (l > r) return errc::invalid_argument;
        if (l == r) return std::uint64_t{0};
        auto it = data_.lower_bound(l);
        if (it != data_.begin() && std::prev(it)->second >= l) --it;
        std::uint64_t previous = 0;
        while (it != data_.end() && it->first <= r) {
            previous += length(it->first, it->second);
            l = (std::min)(l, it->first);
            r = (std::max)(r, it->second);
            it = data_.erase(it);
        }
        data_.emplace_hint(it, l, r);
        return length(l, r) - previous;
    }
    result<std::uint64_t> remove(coordinate l, coordinate r) {
        if (l > r) return errc::invalid_argument;
        std::uint64_t removed = 0;
        if (l == r) return removed;
        auto it = first(data_, l);
        while (it != data_.end() && it->first < r) {
            const auto a = it->first, b = it->second;
            removed += length((std::max)(a, l), (std::min)(b, r));
            it = data_.erase(it);
            if (a < l) data_.emplace_hint(it, a, l);
            if (b > r) data_.emplace_hint(it, r, b);
        }
        return removed;
    }
    result<std::vector<span>> gaps(coordinate l, coordinate r) const {
        if (l > r) return errc::invalid_argument;
        std::vector<span> out;
        visit_gaps(l, r, [&](coordinate a, coordinate b) {
            out.emplace_back(a, b);
            return true;
        });
        return out;
    }
    result<coordinate> first_gap(coordinate l, coordinate r, std::uint64_t width) const {
        if (l > r || !width) return errc::invalid_argument;
        result<coordinate> found(errc::not_found);
        visit_gaps(l, r, [&](coordinate a, coordinate b) {
            if (length(a, b) < width) return true;
            found = a;
            return false;
        });
        return found;
    }
    interval_set intersection(const interval_set& other) const {
        interval_set out;
        auto a = data_.begin(), b = other.data_.begin();
        while (a != data_.end() && b != other.data_.end()) {
            const auto l = (std::max)(a->first, b->first);
            const auto r = (std::min)(a->second, b->second);
            if (l < r) out.data_.emplace_hint(out.data_.end(), l, r);
            if (a->second < b->second) ++a;
            else ++b;
        }
        return out;
    }
    interval_set difference(const interval_set& other) const {
        interval_set out;
        for (auto [l, r] : data_) {
            other.visit_gaps(l, r, [&](coordinate a, coordinate b) {
                out.data_.emplace_hint(out.data_.end(), a, b);
                return true;
            });
        }
        return out;
    }
};

} // namespace cpx::rangeset
