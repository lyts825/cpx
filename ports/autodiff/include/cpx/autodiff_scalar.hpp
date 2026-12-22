#pragma once

#include <cpx/result.hpp>
#include <algorithm>
#include <array>
#include <atomic>
#include <cmath>
#include <cstddef>
#include <cstdint>
#include <limits>
#include <vector>

namespace cpx::autodiff {
namespace detail {

// 下标 0 表示常量。输入占用 1..n，运算节点跟在输入之后。
// 只记录局部偏导和父节点下标，扩容不影响已经返回的变量，也不需要为每条边单独分配内存。
using index = std::uint32_t;
struct operation {
    index left, right;
    double dl, dr;
};

struct tape {
    std::vector<operation> ops;
    std::vector<double> adjoints;
    std::size_t inputs = 0, limit = 0;
    std::uint64_t base = 0;
    errc error = errc::ok;
};

// 每个反向记录占用独立的编号区间，跨线程或嵌套回调的同名槽位也不会互相混淆。
// 线程按块领取编号，只在本地余量不足时访问共享计数器。区间不对应实际内存分配。
struct context {
    tape* current = nullptr;
    std::uint64_t next = 0, remaining = 0;

    std::uint64_t claim(std::size_t count) {
        static std::atomic<std::uint64_t> cursor{1};
        if (remaining < count) {
            remaining = std::uint64_t{1} << 32;
            next = cursor.fetch_add(remaining, std::memory_order_relaxed);
        }
        const auto base = next;
        next += count;
        remaining -= count;
        return base;
    }
};

inline thread_local context local;

struct recording {
    tape* previous;

    explicit recording(tape& t) : previous(local.current) {
        local.current = &t;
        t.base = local.claim(t.limit);
    }
    ~recording() {
        local.current->base = 0;
        local.current = previous;
    }
    recording(const recording&) = delete;
    recording& operator=(const recording&) = delete;
};

// 变量只保存一个编号和一个 double。记录时把编号还原为 32 位局部下标。
// 0 表示普通常量，1 留给已经离开回调的非法运算。活动变量只在当前回调中有效。
struct trace {
    std::uint64_t id = 0;

    bool active() const { return id != 0; }
    index slot(tape& t) const {
        if (!id) return 0;
        const auto i = id - t.base;
        if (i == 0 || i > t.inputs + t.ops.size()) {
            t.error = errc::invalid_argument;
            return 0;
        }
        return static_cast<index>(i);
    }

    static trace chain(trace a, double da, trace b, double db) {
        if (!a.id && !b.id) return {};
        auto* t = local.current;
        if (!t) return {1};
        const auto left = a.slot(*t), right = b.slot(*t);
        if (t->error != errc::ok) return {};
        if (t->ops.size() >= t->limit - t->inputs) {
            t->error = errc::too_large;
            return {};
        }
        // 一元运算和含常量的二元运算只需反传一条边。
        if (left) t->ops.push_back({left, right, da, db});
        else t->ops.push_back({right, 0, db, 0});
        return {t->base + t->inputs + t->ops.size()};
    }
};

// 固定维数的前向模式直接传播各方向的切向量。active 单独区分常量与当前恰好为零的导数，
// 例如负底数的常量整数次幂不用计算关于指数的偏导。
template<std::size_t N>
struct tangent {
    std::array<double, N> values{};
    bool variable = false;

    bool active() const { return variable; }
    static tangent chain(const tangent& a, double da, const tangent& b, double db) {
        tangent out;
        out.variable = a.variable || b.variable;
        for (std::size_t i = 0; i < N; ++i)
            out.values[i] = (a.variable ? da * a.values[i] : 0.0) +
                            (b.variable ? db * b.values[i] : 0.0);
        return out;
    }
};

struct access;
} // namespace detail

// 常数可以参与混合运算。刻意不提供到 double 的隐式转换，防止赋值或调用外部函数时丢失导数。
// 需要查看原值时显式调用 value()，分支比较也只比较原值。
template<class D>
class scalar {
    double value_ = 0;
    D data_{};
    friend struct detail::access;

    scalar(double value, const D& data) : value_(value), data_(data) {}

public:
    scalar() = default;
    scalar(double value) : value_(value) {}
    double value() const { return value_; }

    friend scalar operator+(const scalar& a) { return a; }
    friend scalar operator-(const scalar& a) {
        return {-a.value_, D::chain(a.data_, -1, {}, 0)};
    }
    friend scalar operator+(const scalar& a, const scalar& b) {
        return {a.value_ + b.value_, D::chain(a.data_, 1, b.data_, 1)};
    }
    friend scalar operator-(const scalar& a, const scalar& b) {
        return {a.value_ - b.value_, D::chain(a.data_, 1, b.data_, -1)};
    }
    friend scalar operator*(const scalar& a, const scalar& b) {
        return {a.value_ * b.value_, D::chain(a.data_, b.value_, b.data_, a.value_)};
    }
    friend scalar operator/(const scalar& a, const scalar& b) {
        const double q = a.value_ / b.value_;
        // 用商再除一次，避免先把极大或极小的分母平方。
        return {q, D::chain(a.data_, 1 / b.value_, b.data_, -q / b.value_)};
    }

    scalar& operator+=(const scalar& b) { return *this = *this + b; }
    scalar& operator-=(const scalar& b) { return *this = *this - b; }
    scalar& operator*=(const scalar& b) { return *this = *this * b; }
    scalar& operator/=(const scalar& b) { return *this = *this / b; }

    friend bool operator==(const scalar& a, const scalar& b) { return a.value_ == b.value_; }
    friend bool operator!=(const scalar& a, const scalar& b) { return a.value_ != b.value_; }
    friend bool operator<(const scalar& a, const scalar& b) { return a.value_ < b.value_; }
    friend bool operator>(const scalar& a, const scalar& b) { return a.value_ > b.value_; }
    friend bool operator<=(const scalar& a, const scalar& b) { return a.value_ <= b.value_; }
    friend bool operator>=(const scalar& a, const scalar& b) { return a.value_ >= b.value_; }
};

using var = scalar<detail::trace>;
template<std::size_t N>
using dual = scalar<detail::tangent<N>>;

namespace detail {
struct access {
    template<class D>
    static const D& data(const scalar<D>& x) { return x.data_; }
    template<class D>
    static scalar<D> make(double value, const D& data) { return {value, data}; }
};
} // namespace detail

// 提取数值用于分支或外部函数。返回值不再携带导数，不能用它替换目标中的活动变量。
inline double value(double x) { return x; }
template<class D> double value(const scalar<D>& x) { return x.value(); }

// 原子运算的扩展入口。调用方提供原函数值和对各个直接参数的偏导。
// 两种模式共用同一条链式法则，变量重复出现时两条边都要累加。
inline double unary(double, double output, double) { return output; }
inline double binary(double, double, double output, double, double) { return output; }

template<class D>
scalar<D> unary(const scalar<D>& x, double value, double dx) {
    return detail::access::make(value, D::chain(detail::access::data(x), dx, {}, 0));
}

template<class D>
scalar<D> binary(const scalar<D>& x, const scalar<D>& y, double value, double dx, double dy) {
    return detail::access::make(value, D::chain(detail::access::data(x), dx, detail::access::data(y), dy));
}

} // namespace cpx::autodiff
