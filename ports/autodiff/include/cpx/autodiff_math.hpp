#pragma once

#include <cpx/autodiff_scalar.hpp>

namespace cpx::autodiff {

// 同一个泛型目标可接受 double、var 或 dual。回调中也可以使用
// using std::sin; sin(x) 这样的写法，让参数类型选择对应重载。
using std::abs;
using std::acos;
using std::acosh;
using std::asin;
using std::asinh;
using std::atan;
using std::atan2;
using std::atanh;
using std::cbrt;
using std::cos;
using std::cosh;
using std::erf;
using std::erfc;
using std::exp;
using std::exp2;
using std::expm1;
using std::fabs;
using std::hypot;
using std::log;
using std::log10;
using std::log1p;
using std::log2;
using std::pow;
using std::sin;
using std::sinh;
using std::sqrt;
using std::tan;
using std::tanh;

// 每个函数只产生一个运算节点。能由原函数值直接得到的导数无需再次调用数学库。
template<class D> scalar<D> exp(const scalar<D>& x) {
    const double y = std::exp(x.value());
    return unary(x, y, y);
}

template<class D> scalar<D> exp2(const scalar<D>& x) {
    const double y = std::exp2(x.value());
    return unary(x, y, y * 0.69314718055994530942);
}

template<class D> scalar<D> expm1(const scalar<D>& x) {
    return unary(x, std::expm1(x.value()), std::exp(x.value()));
}

template<class D> scalar<D> log(const scalar<D>& x) {
    return unary(x, std::log(x.value()), 1 / x.value());
}

template<class D> scalar<D> log2(const scalar<D>& x) {
    return unary(x, std::log2(x.value()), 1.44269504088896340736 / x.value());
}

template<class D> scalar<D> log10(const scalar<D>& x) {
    return unary(x, std::log10(x.value()), 0.43429448190325182765 / x.value());
}

template<class D> scalar<D> log1p(const scalar<D>& x) {
    return unary(x, std::log1p(x.value()), 1 / (1 + x.value()));
}

template<class D> scalar<D> sqrt(const scalar<D>& x) {
    const double y = std::sqrt(x.value());
    return unary(x, y, 0.5 / y);
}

template<class D> scalar<D> cbrt(const scalar<D>& x) {
    const double y = std::cbrt(x.value());
    return unary(x, y, (1.0 / 3) / (y * y));
}

template<class D> scalar<D> sin(const scalar<D>& x) {
    return unary(x, std::sin(x.value()), std::cos(x.value()));
}

template<class D> scalar<D> cos(const scalar<D>& x) {
    return unary(x, std::cos(x.value()), -std::sin(x.value()));
}

template<class D> scalar<D> tan(const scalar<D>& x) {
    const double y = std::tan(x.value());
    return unary(x, y, 1 + y * y);
}

template<class D> scalar<D> asin(const scalar<D>& x) {
    const double v = x.value();
    return unary(x, std::asin(v), 1 / std::sqrt((1 - v) * (1 + v)));
}

template<class D> scalar<D> acos(const scalar<D>& x) {
    const double v = x.value();
    return unary(x, std::acos(v), -1 / std::sqrt((1 - v) * (1 + v)));
}

template<class D> scalar<D> atan(const scalar<D>& x) {
    const double v = x.value();
    const double r = std::hypot(1.0, v);
    return unary(x, std::atan(v), (1 / r) / r);
}

template<class D> scalar<D> sinh(const scalar<D>& x) {
    return unary(x, std::sinh(x.value()), std::cosh(x.value()));
}

template<class D> scalar<D> cosh(const scalar<D>& x) {
    return unary(x, std::cosh(x.value()), std::sinh(x.value()));
}

template<class D> scalar<D> tanh(const scalar<D>& x) {
    // 大输入下 tanh 已舍入成 ±1 时，导数仍可能可以表示。
    const double t = std::exp(-2 * std::abs(x.value()));
    return unary(x, std::tanh(x.value()), 4 * t / ((1 + t) * (1 + t)));
}

template<class D> scalar<D> asinh(const scalar<D>& x) {
    return unary(x, std::asinh(x.value()), 1 / std::hypot(1.0, x.value()));
}

template<class D> scalar<D> acosh(const scalar<D>& x) {
    const double v = x.value();
    return unary(x, std::acosh(v), (1 / std::sqrt(v - 1)) / std::sqrt(v + 1));
}

template<class D> scalar<D> atanh(const scalar<D>& x) {
    const double v = x.value();
    return unary(x, std::atanh(v), 1 / ((1 - v) * (1 + v)));
}

template<class D> scalar<D> erf(const scalar<D>& x) {
    const double v = x.value();
    return unary(x, std::erf(v), 1.12837916709551257390 * std::exp(-v * v));
}

template<class D> scalar<D> erfc(const scalar<D>& x) {
    const double v = x.value();
    return unary(x, std::erfc(v), -1.12837916709551257390 * std::exp(-v * v));
}

// 绝对值在零点采用子梯度 0。其他分段函数按实际执行的分支求导。
template<class D> scalar<D> abs(const scalar<D>& x) {
    const double v = x.value();
    return unary(x, std::abs(v), v > 0 ? 1 : (v < 0 ? -1 : 0));
}

template<class D> scalar<D> fabs(const scalar<D>& x) { return abs(x); }

template<class D> scalar<D> pow(const scalar<D>& x, const scalar<D>& y) {
    const double a = x.value(), b = y.value();
    const double v = std::pow(a, b);
    // 单独处理常量指数 0 和 1，避免在原点计算 0 * pow(0, -1)。
    double dx = 0, dy = 0;
    if (detail::access::data(x).active() && b != 0)
        dx = b == 1 ? 1 : b * std::pow(a, b - 1);
    if (detail::access::data(y).active())
        dy = a == 0 && b > 0 ? 0 : v * std::log(a);
    return binary(x, y, v, dx, dy);
}

template<class D> scalar<D> pow(const scalar<D>& x, double y) { return pow(x, scalar<D>(y)); }
template<class D> scalar<D> pow(double x, const scalar<D>& y) { return pow(scalar<D>(x), y); }

template<class D> scalar<D> hypot(const scalar<D>& x, const scalar<D>& y) {
    const double r = std::hypot(x.value(), y.value());
    return binary(x, y, r, x.value() / r, y.value() / r);
}

template<class D> scalar<D> hypot(const scalar<D>& x, double y) { return hypot(x, scalar<D>(y)); }
template<class D> scalar<D> hypot(double x, const scalar<D>& y) { return hypot(scalar<D>(x), y); }

template<class D> scalar<D> atan2(const scalar<D>& y, const scalar<D>& x) {
    // 局部偏导的分母是 x² + y²。先缩放，避免大坐标平方溢出或小坐标下溢。
    const double s = (std::max)(std::abs(x.value()), std::abs(y.value()));
    const double a = x.value() / s, b = y.value() / s;
    const double d = a * a + b * b;
    return binary(y, x, std::atan2(y.value(), x.value()), a / d / s, -b / d / s);
}

template<class D> scalar<D> atan2(const scalar<D>& y, double x) { return atan2(y, scalar<D>(x)); }
template<class D> scalar<D> atan2(double y, const scalar<D>& x) { return atan2(scalar<D>(y), x); }

} // namespace cpx::autodiff
