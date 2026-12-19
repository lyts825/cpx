#pragma once

#include <cpx/result.hpp>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <iterator>
#include <limits>
#include <list>
#include <map>
#include <memory>
#include <unordered_map>
#include <utility>

namespace cpx::cache {

// Frequency buckets are ordered from cold to hot. The front of a bucket
// was used most recently. A hit only needs to examine the adjacent bucket.
template<class Key, class T, class Hash = std::hash<Key>, class Equal = std::equal_to<Key>>
class lfu {
    struct bucket {
        std::uint64_t frequency;
        std::list<Key> keys;
    };
    using buckets = std::list<bucket>;
    struct item {
        T value;
        typename buckets::iterator group;
        typename std::list<Key>::iterator position;
    };
    std::size_t capacity_;
    buckets groups_;
    std::unordered_map<Key, item, Hash, Equal> items_;

    void touch(item& entry) {
        const auto old = entry.group;
        auto next = old;
        if (old->frequency < (std::numeric_limits<std::uint64_t>::max)()) {
            ++next;
            if (next == groups_.end() || next->frequency != old->frequency + 1)
                next = groups_.insert(next, bucket{old->frequency + 1, {}});
        }
        next->keys.splice(next->keys.begin(), old->keys, entry.position);
        entry.group = next;
        if (old->keys.empty()) groups_.erase(old);
    }
    void evict() {
        auto& keys = groups_.front().keys;
        items_.erase(keys.back());
        keys.pop_back();
        if (keys.empty()) groups_.pop_front();
    }

public:
    explicit lfu(std::size_t capacity) : capacity_(capacity) {}
    lfu(const lfu&) = delete;
    lfu& operator=(const lfu&) = delete;
    lfu(lfu&&) = default;
    lfu& operator=(lfu&&) = default;

    std::size_t size() const noexcept { return items_.size(); }
    std::size_t capacity() const noexcept { return capacity_; }
    void resize(std::size_t capacity) {
        capacity_ = capacity;
        while (size() > capacity_) evict();
    }
    const T* peek(const Key& key) const {
        const auto it = items_.find(key);
        return it == items_.end() ? nullptr : std::addressof(it->second.value);
    }
    const T* get(const Key& key) {
        auto it = items_.find(key);
        if (it == items_.end()) return nullptr;
        touch(it->second);
        return std::addressof(it->second.value);
    }
    std::uint64_t frequency(const Key& key) const {
        auto it = items_.find(key);
        return it == items_.end() ? 0 : it->second.group->frequency;
    }
    bool put(Key key, T value) {
        if (!capacity_) return false;
        if (auto it = items_.find(key); it != items_.end()) {
            it->second.value = std::move(value);
            touch(it->second);
            return true;
        }
        if (size() == capacity_) evict();
        // Stage both lists until the map owns the value. A throwing copy or
        // move cannot leave an empty bucket or a key with no matching item.
        std::list<Key> pending;
        pending.push_front(key);
        buckets fresh;
        if (groups_.empty() || groups_.front().frequency != 1) fresh.push_back({1, {}});
        auto group = fresh.empty() ? groups_.begin() : fresh.begin();
        items_.emplace(std::move(key), item{std::move(value), group, pending.begin()});
        group->keys.splice(group->keys.begin(), pending);
        groups_.splice(groups_.begin(), fresh);
        return true;
    }
    bool erase(const Key& key) {
        auto it = items_.find(key);
        if (it == items_.end()) return false;
        const auto group = it->second.group;
        group->keys.erase(it->second.position);
        if (group->keys.empty()) groups_.erase(group);
        items_.erase(it);
        return true;
    }
};

// Caller-controlled monotonic time. Reads update recency but do not extend
// the deadline. One timer per live entry bounds memory under repeated writes.
template<class Key, class T, class Hash = std::hash<Key>, class Equal = std::equal_to<Key>>
class expiring_lru {
    using time = std::uint64_t;
    using timers = std::multimap<time, Key>;
    struct item {
        T value;
        typename timers::iterator deadline;
        typename std::list<Key>::iterator position;
    };
    std::size_t capacity_;
    time now_ = 0;
    std::list<Key> recent_;
    timers expiry_;
    std::unordered_map<Key, item, Hash, Equal> items_;

public:
    explicit expiring_lru(std::size_t capacity) : capacity_(capacity) {}
    expiring_lru(const expiring_lru&) = delete;
    expiring_lru& operator=(const expiring_lru&) = delete;
    expiring_lru(expiring_lru&&) = default;
    expiring_lru& operator=(expiring_lru&&) = default;

    std::size_t size() const noexcept { return items_.size(); }
    std::size_t capacity() const noexcept { return capacity_; }
    time now() const noexcept { return now_; }
    bool erase(const Key& key) {
        auto it = items_.find(key);
        if (it == items_.end()) return false;
        expiry_.erase(it->second.deadline);
        recent_.erase(it->second.position);
        items_.erase(it);
        return true;
    }
    void resize(std::size_t capacity) {
        capacity_ = capacity;
        while (size() > capacity_) erase(recent_.back());
    }
    result<std::size_t> advance_to(time tick) {
        if (tick < now_) return errc::invalid_argument;
        now_ = tick;
        const auto before = size();
        while (!expiry_.empty() && expiry_.begin()->first <= now_) erase(expiry_.begin()->second);
        return before - size();
    }
    const T* peek(const Key& key) const {
        const auto it = items_.find(key);
        return it == items_.end() ? nullptr : std::addressof(it->second.value);
    }
    const T* get(const Key& key) {
        auto it = items_.find(key);
        if (it == items_.end()) return nullptr;
        recent_.splice(recent_.begin(), recent_, it->second.position);
        return std::addressof(it->second.value);
    }
    result<bool> put(Key key, T value, time ttl) {
        if (!ttl || !capacity_) {
            erase(key);
            return false;
        }
        if (ttl > (std::numeric_limits<time>::max)() - now_) return errc::too_large;
        erase(key);
        if (size() == capacity_) erase(recent_.back());
        // Prepare list and timer nodes before committing any index. Splicing
        // and transferring the timer node do not copy the key or the value.
        std::list<Key> pending;
        pending.push_front(key);
        timers staged;
        auto timer = staged.emplace(now_ + ttl, key);
        auto entry = items_.emplace(std::move(key), item{std::move(value), {}, pending.begin()});
        entry.first->second.deadline = expiry_.insert(staged.extract(timer));
        recent_.splice(recent_.begin(), pending);
        return true;
    }
};

} // namespace cpx::cache
