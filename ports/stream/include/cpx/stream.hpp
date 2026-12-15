#pragma once

#include <cpx/bits.hpp>
#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <limits>
#include <map>
#include <random>
#include <string_view>
#include <utility>
#include <vector>

namespace cpx::stream {

namespace detail {

// Hash the key once, then mix in each row number. All arithmetic is uint64_t
// on both native and Wasm targets. These are non-cryptographic hashes.
inline std::uint64_t hash_key(std::string_view key, std::uint64_t seed) {
    auto h = std::uint64_t{14695981039346656037ULL} ^ seed;
    for (unsigned char byte : key) {
        h ^= byte;
        h *= 1099511628211ULL;
    }
    return h;
}

inline std::size_t slot(std::uint64_t hash, unsigned row, std::size_t width) {
    auto x = hash + (row + 1) * 0x9e3779b97f4a7c15ULL;
    x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9ULL;
    x = (x ^ (x >> 27)) * 0x94d049bb133111ebULL;
    return static_cast<std::size_t>((x ^ (x >> 31)) % width);
}

} // namespace detail

class bloom_filter {
    bits::dynamic_bitset bits_;
    unsigned hashes_;
    std::uint64_t seed_;

    bloom_filter(std::size_t n, unsigned hashes, std::uint64_t seed)
        : bits_(n), hashes_(hashes), seed_(seed) {}

public:
    static result<bloom_filter> create(std::size_t bit_count, unsigned hashes = 7,
                                        std::uint64_t seed = 0) {
        if (!bit_count || !hashes || hashes > 64) return errc::invalid_argument;
        return bloom_filter(bit_count, hashes, seed);
    }

    std::size_t bit_count() const noexcept { return bits_.size(); }
    std::size_t set_bits() const { return bits_.count(); }
    void clear() { bits_.reset(); }

    void add(std::string_view key) {
        if (!bit_count()) return;
        const auto h = detail::hash_key(key, seed_);
        for (unsigned i = 0; i < hashes_; ++i)
            (void)bits_.set(detail::slot(h, i, bit_count()));
    }

    bool possibly_contains(std::string_view key) const {
        if (!bit_count()) return false;
        const auto h = detail::hash_key(key, seed_);
        for (unsigned i = 0; i < hashes_; ++i)
            if (!*bits_.test(detail::slot(h, i, bit_count()))) return false;
        return true;
    }

    result<void> merge(const bloom_filter& other) {
        if (hashes_ != other.hashes_ || seed_ != other.seed_) return errc::invalid_argument;
        return bits_.or_with(other.bits_);
    }
};

// Count-Min sketch for nonnegative increments. Total weight bounds each
// counter, so checking it once prevents partial updates and merges on overflow.
class count_min_sketch {
    std::size_t width_;
    unsigned depth_;
    std::uint64_t seed_, total_ = 0;
    std::vector<std::uint64_t> counters_;

    count_min_sketch(std::size_t width, unsigned depth, std::uint64_t seed)
        : width_(width), depth_(depth), seed_(seed), counters_(width * depth) {}

    std::size_t index(std::uint64_t h, unsigned row) const {
        return row * width_ + detail::slot(h, row, width_);
    }

public:
    static result<count_min_sketch> create(std::size_t width, unsigned depth = 4,
                                           std::uint64_t seed = 0) {
        if (!width || !depth || depth > 64) return errc::invalid_argument;
        if (width > std::vector<std::uint64_t>().max_size() / depth) return errc::too_large;
        return count_min_sketch(width, depth, seed);
    }

    std::uint64_t total() const noexcept { return total_; }

    result<void> add(std::string_view key, std::uint64_t amount = 1) {
        if (counters_.empty()) return errc::invalid_argument;
        if (amount > (std::numeric_limits<std::uint64_t>::max)() - total_) return errc::too_large;
        const auto h = detail::hash_key(key, seed_);
        for (unsigned i = 0; i < depth_; ++i) counters_[index(h, i)] += amount;
        total_ += amount;
        return {};
    }

    std::uint64_t estimate(std::string_view key) const {
        if (counters_.empty()) return 0;
        const auto h = detail::hash_key(key, seed_);
        auto count = total_;
        for (unsigned i = 0; i < depth_; ++i)
            count = (std::min)(count, counters_[index(h, i)]);
        return count;
    }

    result<void> merge(const count_min_sketch& other) {
        if (width_ != other.width_ || depth_ != other.depth_ || seed_ != other.seed_ ||
            counters_.size() != other.counters_.size()) return errc::invalid_argument;
        if (other.total_ > (std::numeric_limits<std::uint64_t>::max)() - total_)
            return errc::too_large;
        for (std::size_t i = 0; i < counters_.size(); ++i) counters_[i] += other.counters_[i];
        total_ += other.total_;
        return {};
    }
};

struct frequency_bounds {
    std::uint64_t lower, upper;
};

// Misra-Gries. A reduction discards one occurrence of capacity + 1 distinct
// keys. At most one occurrence of any particular key is lost in each round.
template<class Key, class Compare = std::less<>>
class heavy_hitters {
    std::size_t capacity_;
    std::map<Key, std::uint64_t, Compare> counts_;
    std::uint64_t total_ = 0, rounds_ = 0;

public:
    explicit heavy_hitters(std::size_t capacity, Compare before = {})
        : capacity_(capacity), counts_(std::move(before)) {}

    std::uint64_t total() const noexcept { return total_; }
    const std::map<Key, std::uint64_t, Compare>& candidates() const noexcept { return counts_; }

    result<void> add(Key key) {
        if (total_ == (std::numeric_limits<std::uint64_t>::max)()) return errc::too_large;
        auto found = counts_.find(key);
        if (found != counts_.end()) ++found->second;
        else if (counts_.size() < capacity_) counts_.emplace(std::move(key), 1);
        else {
            for (auto it = counts_.begin(); it != counts_.end(); ) {
                if (--it->second == 0) it = counts_.erase(it);
                else ++it;
            }
            ++rounds_;
        }
        ++total_;
        return {};
    }

    frequency_bounds bounds(const Key& key) const {
        const auto it = counts_.find(key);
        const auto lower = it == counts_.end() ? std::uint64_t{0} : it->second;
        return {lower, lower + rounds_};
    }
};

// Reservoir sampling (Algorithm R). Only the stored sample depends on the
// requested capacity, not on the number of items observed so far.
template<class T>
class reservoir {
    std::size_t capacity_;
    std::uint64_t seen_ = 0;
    std::mt19937_64 engine_;
    std::vector<T> sample_;

public:
    reservoir(std::size_t capacity, std::uint64_t seed) : capacity_(capacity), engine_(seed) {}

    std::uint64_t seen() const noexcept { return seen_; }
    const std::vector<T>& sample() const noexcept { return sample_; }

    result<void> add(T value) {
        if (seen_ == (std::numeric_limits<std::uint64_t>::max)()) return errc::too_large;
        if (sample_.size() < capacity_) sample_.push_back(std::move(value));
        else if (capacity_) {
            const auto i = std::uniform_int_distribution<std::uint64_t>(0, seen_)(engine_);
            if (i < capacity_) sample_[static_cast<std::size_t>(i)] = std::move(value);
        }
        ++seen_;
        return {};
    }
};

} // namespace cpx::stream
