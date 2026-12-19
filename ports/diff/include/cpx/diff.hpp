#pragma once

#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

namespace cpx::diff {

enum class operation { keep, erase, insert };

template<class Sequence>
struct change {
    operation op;
    Sequence data;
};

template<class Sequence>
using script = std::vector<change<Sequence>>;

inline constexpr std::size_t default_cell_limit = 16'000'000;

namespace detail {

// Hirschberg's split only needs the last LCS row from each direction.
// The row buffers are destroyed before either recursive call.
template<class Input, class Output>
class builder {
    const Input& a_;
    const Input& b_;
    script<Output> out_;

    void emit(operation op, const Input& input, std::size_t i, std::size_t end) {
        if (i == end) return;
        if (out_.empty() || out_.back().op != op) out_.push_back({op, {}});
        auto& data = out_.back().data;
        for (; i < end; ++i) data.push_back(input[i]);
    }

    std::vector<std::size_t> scores(std::size_t al, std::size_t ar, std::size_t bl,
                                    std::size_t br, bool reverse) const {
        std::vector<std::size_t> row(br - bl + 1);
        for (std::size_t i = 0; i < ar - al; ++i) {
            const auto& x = a_[reverse ? ar - 1 - i : al + i];
            std::size_t diagonal = 0;
            for (std::size_t j = 0; j < br - bl; ++j) {
                const auto old = row[j + 1];
                row[j + 1] = x == b_[reverse ? br - 1 - j : bl + j]
                           ? diagonal + 1 : (std::max)(old, row[j]);
                diagonal = old;
            }
        }
        return row;
    }

    std::size_t split(std::size_t al, std::size_t mid, std::size_t ar,
                      std::size_t bl, std::size_t br) const {
        auto left = scores(al, mid, bl, br, false);
        auto right = scores(mid, ar, bl, br, true);
        std::size_t best = 0, cut = bl;
        for (auto i = bl; i <= br; ++i) {
            const auto score = left[i - bl] + right[br - i];
            if (score > best) { best = score; cut = i; }
        }
        return cut;
    }

    void solve(std::size_t al, std::size_t ar, std::size_t bl, std::size_t br) {
        if (al == ar) return emit(operation::insert, b_, bl, br);
        if (bl == br) return emit(operation::erase, a_, al, ar);
        if (ar - al == 1) {
            auto i = bl;
            while (i < br && !(a_[al] == b_[i])) ++i;
            if (i == br) {
                emit(operation::erase, a_, al, ar);
                return emit(operation::insert, b_, bl, br);
            }
            emit(operation::insert, b_, bl, i);
            emit(operation::keep, a_, al, ar);
            return emit(operation::insert, b_, i + 1, br);
        }
        const auto mid = al + (ar - al) / 2;
        const auto cut = split(al, mid, ar, bl, br);
        solve(al, mid, bl, cut);
        solve(mid, ar, cut, br);
    }

public:
    builder(const Input& from, const Input& to) : a_(from), b_(to) {}

    result<script<Output>> make(std::size_t limit) {
        auto ar = a_.size(), br = b_.size();
        std::size_t first = 0;
        while (first < ar && first < br && a_[first] == b_[first]) ++first;
        while (first < ar && first < br && a_[ar - 1] == b_[br - 1]) { --ar; --br; }
        const auto width = br - first;
        if (width && ar - first > limit / width) return errc::too_large;
        if (ar - first > 1 && width >= std::vector<std::size_t>{}.max_size()) return errc::too_large;
        emit(operation::keep, a_, 0, first);
        solve(first, ar, first, br);
        emit(operation::keep, a_, ar, a_.size());
        return std::move(out_);
    }
};

template<class Input, class Output>
result<Output> replay(const Input& source, const script<Output>& changes) {
    std::size_t pos = 0, length = 0;
    Output out;
    for (const auto& item : changes) {
        const auto op = item.op;
        if (item.data.empty() || (op != operation::keep && op != operation::erase &&
                                  op != operation::insert)) return errc::invalid_data;
        if (op != operation::insert) {
            if (item.data.size() > source.size() - pos) return errc::invalid_data;
            for (const auto& x : item.data)
                if (!(source[pos++] == x)) return errc::invalid_data;
        }
        if (op != operation::erase) {
            if (item.data.size() > out.max_size() - length) return errc::too_large;
            length += item.data.size();
        }
    }
    if (pos != source.size()) return errc::invalid_data;
    out.reserve(length);
    for (const auto& item : changes)
        if (item.op != operation::erase)
            out.insert(out.end(), item.data.begin(), item.data.end());
    return out;
}

} // namespace detail

inline result<script<std::string>> between(std::string_view a, std::string_view b,
                                           std::size_t limit = default_cell_limit) {
    return detail::builder<std::string_view, std::string>(a, b).make(limit);
}
inline result<script<std::u32string>> between(std::u32string_view a, std::u32string_view b,
                                              std::size_t limit = default_cell_limit) {
    return detail::builder<std::u32string_view, std::u32string>(a, b).make(limit);
}
template<class T>
result<script<std::vector<T>>> between(const std::vector<T>& a, const std::vector<T>& b,
                                       std::size_t limit = default_cell_limit) {
    return detail::builder<std::vector<T>, std::vector<T>>(a, b).make(limit);
}

inline result<std::string> apply(std::string_view source, const script<std::string>& changes) {
    return detail::replay(source, changes);
}
inline result<std::u32string> apply(std::u32string_view source, const script<std::u32string>& changes) {
    return detail::replay(source, changes);
}
template<class T>
result<std::vector<T>> apply(const std::vector<T>& source, const script<std::vector<T>>& changes) {
    return detail::replay(source, changes);
}

template<class Sequence>
script<Sequence> invert(script<Sequence> changes) {
    for (auto& item : changes) {
        if (item.op == operation::insert) item.op = operation::erase;
        else if (item.op == operation::erase) item.op = operation::insert;
    }
    return changes;
}

} // namespace cpx::diff
