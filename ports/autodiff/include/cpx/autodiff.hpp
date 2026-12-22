#pragma once

#include <cpx/autodiff_math.hpp>
#include <functional>
#include <type_traits>
#include <utility>

namespace cpx::autodiff {

using point = std::vector<double>;
using variables = std::vector<var>;

struct value_gradient {
    double value;
    point gradient;
};

// 固定维数时，输入、输出和中间切向量都用数组，不需要动态分配。
template<std::size_t N>
struct fixed_gradient {
    double value;
    std::array<double, N> gradient;
};

namespace detail {

// 支持直接返回求导标量、数值常量或相应的 cpx::result，原样传递用户的错误信息。
template<class Scalar, class T>
result<Scalar> read(const T& x) {
    static_assert(std::is_same_v<T, Scalar> || std::is_arithmetic_v<T>,
                  "Return a differentiable scalar or cpx::result of that scalar");
    return Scalar(x);
}

template<class Scalar, class T>
result<Scalar> read(const result<T>& x) {
    if (!x) return x.error();
    return read<Scalar>(*x);
}

inline bool finite(double x) { return std::isfinite(x); }

template<std::size_t N>
dual<N> seed(double value, std::size_t i) {
    tangent<N> d;
    d.variable = true;
    d.values[i] = 1;
    return access::make(value, d);
}

// 输入变量没有父节点。先给输出播种 1，再按逆序把贡献加到父节点。
// 同一变量出现在两条边上时，两条贡献都要保留。未影响返回值的运算无需反传。
inline result<void> reverse(tape& t, const var& output, point& gradient) {
    if (t.error != errc::ok) return t.error;
    const auto root = access::data(output).slot(t);
    if (t.error != errc::ok) return t.error;
    if (!finite(output.value())) return errc::invalid_data;
    if (root <= t.inputs) {
        gradient.assign(t.inputs, 0);
        if (root) gradient[root - 1] = 1;
        return {};
    }

    auto& adj = t.adjoints;
    adj.assign(static_cast<std::size_t>(root) + 1, 0);
    adj[root] = 1;
    for (std::size_t i = root; i > t.inputs; --i) {
        const auto weight = adj[i];
        if (weight == 0) continue;
        const auto& op = t.ops[i - t.inputs - 1];
        adj[op.left] += weight * op.dl;
        if (op.right) adj[op.right] += weight * op.dr;
    }
    const auto end = adj.begin() + 1 + t.inputs;
    if (!std::all_of(adj.begin() + 1, end, finite)) return errc::invalid_data;
    gradient.assign(adj.begin() + 1, end);
    return {};
}

} // namespace detail

// 一个工作区可顺序求解不同输入、不同分支的目标。每次重新记录当前路径，
// 复用输入和内部数组。反向模式的节点上限包括自变量和运算，常量不占节点。
class workspace {
    detail::tape tape_;
    variables args_;
    static constexpr std::size_t width = 4;
    std::vector<dual<width>> small_;

public:
    explicit workspace(std::size_t max_nodes = 1'000'000) {
        const auto max_index = (std::numeric_limits<detail::index>::max)();
        tape_.limit = (std::min)({max_nodes, static_cast<std::size_t>(max_index),
                                 tape_.adjoints.max_size() - 1, tape_.ops.max_size()});
    }

    workspace(const workspace&) = delete;
    workspace& operator=(const workspace&) = delete;

    // 返回上一次完成记录的规模，方便按实际问题调整内存预算。
    std::size_t nodes() const { return tape_.inputs + tape_.ops.size(); }

    // 成功时返回函数值并覆盖 gradient。失败时保留调用方原有的输出。
    // 同一个工作区不能递归进入，另一个工作区可在回调中独立使用。
    template<class Objective>
    result<double> evaluate(const point& x, Objective&& objective, point& gradient) {
        if (x.empty() || tape_.base || !std::all_of(x.begin(), x.end(), detail::finite))
            return errc::invalid_argument;
        if (x.size() > tape_.limit || x.size() > args_.max_size()) return errc::too_large;
        tape_.ops.clear();
        tape_.inputs = x.size();
        tape_.error = errc::ok;
        args_.resize(x.size());

        // 即使用户函数抛出异常也必须恢复外层记录，并允许下一次调用重用此工作区。
        detail::recording scope(tape_);
        for (std::size_t i = 0; i < x.size(); ++i)
            args_[i] = detail::access::make(x[i], detail::trace{tape_.base + i + 1});
        auto output = detail::read<var>(std::invoke(objective, std::as_const(args_)));
        if (!output) return output.error();
        auto status = detail::reverse(tape_, *output, gradient);
        if (!status) return status.error();
        return output->value();
    }

    template<class Objective>
    result<value_gradient> evaluate(const point& x, Objective&& objective) {
        point gradient;
        auto value = evaluate(x, objective, gradient);
        if (!value) return value.error();
        return value_gradient{*value, std::move(gradient)};
    }

    // 供动态选维数的求解器调用。小问题用四个切向分量同时传播，按实际输入长度返回。
    // 只在普通数值回调也接受前向变量时启用。显式要求 var 的回调始终使用反向模式。
    // 上限约束前向切向表或反向节点表。前向表放不下时，仍可尝试反向模式。
    template<class Objective>
    result<double> evaluate_adaptive(const point& x, Objective&& objective, point& gradient) {
        if constexpr (std::is_invocable_r_v<double, Objective&, const point&>) {
            if constexpr (std::is_invocable_v<Objective&, const decltype(small_)&>) {
                if (x.size() <= width && x.size() <= tape_.limit / width) {
                    if (x.empty() || tape_.base || !std::all_of(x.begin(), x.end(), detail::finite))
                        return errc::invalid_argument;
                    tape_.inputs = x.size();
                    tape_.ops.clear();
                    tape_.error = errc::ok;
                    detail::recording scope(tape_);
                    small_.resize(x.size());
                    for (std::size_t i = 0; i < x.size(); ++i)
                        small_[i] = detail::seed<width>(x[i], i);
                    auto output = detail::read<dual<width>>(std::invoke(objective, std::as_const(small_)));
                    if (!output) return output.error();
                    const auto& d = detail::access::data(*output).values;
                    const auto end = d.begin() + x.size();
                    if (!detail::finite(output->value()) || !std::all_of(d.begin(), end, detail::finite))
                        return errc::invalid_data;
                    gradient.assign(d.begin(), end);
                    return output->value();
                }
            }
        }
        return evaluate(x, objective, gradient);
    }
};

// 标量目标只调用一次。需要多次求导时可直接持有 workspace 并复用输出向量。
template<class Objective>
result<value_gradient> value_and_gradient(const point& x, Objective&& objective,
                                          std::size_t max_nodes = 1'000'000) {
    return workspace(max_nodes).evaluate(x, objective);
}

// 对少量、编译期已知的坐标，一次前向传播获得所有偏导。每个输入用对应的单位向量播种。
template<std::size_t N, class Objective>
result<fixed_gradient<N>> forward_gradient(const std::array<double, N>& x, Objective&& objective) {
    static_assert(N > 0, "Provide at least one differentiable variable");
    std::array<dual<N>, N> args{};
    for (std::size_t i = 0; i < N; ++i) {
        if (!detail::finite(x[i])) return errc::invalid_argument;
        args[i] = detail::seed<N>(x[i], i);
    }
    auto output = detail::read<dual<N>>(std::invoke(objective, std::as_const(args)));
    if (!output) return output.error();
    const auto& gradient = detail::access::data(*output).values;
    if (!detail::finite(output->value()) || !std::all_of(gradient.begin(), gradient.end(), detail::finite))
        return errc::invalid_data;
    return fixed_gradient<N>{output->value(), gradient};
}

// 一元函数只传播一个方向，不建立反向计算图。
template<class Objective>
result<double> derivative(double x, Objective&& objective) {
    auto sample = forward_gradient<1>({x}, [&](const auto& p) { return std::invoke(objective, p[0]); });
    if (!sample) return sample.error();
    return sample->gradient[0];
}

} // namespace cpx::autodiff
