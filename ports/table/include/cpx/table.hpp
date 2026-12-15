#pragma once

#include <cpx/result.hpp>
#include <cpx/text.hpp>
#include <set>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

namespace cpx::table {

using row = std::vector<std::string>;

struct limits {
    std::size_t bytes = 16u << 20;
    std::size_t rows = 100000; // data rows, excluding the header
    std::size_t columns = 256;
    std::size_t cells = 500000; // including the header
};

struct issue {
    std::size_t record = 0, column = 0; // one-based, header is record 1
    std::string_view message;
};

enum class formulas { preserve, prefix_apostrophe };

namespace detail {

inline errc fail(issue* problem, std::size_t record, std::size_t column, std::string_view why,
                 errc code = errc::invalid_data) {
    if (problem) *problem = {record, column, why};
    return code;
}

inline bool needs_prefix(std::string_view s) {
    if (s.empty()) return false;
    if (s[0] == '\t' || s[0] == '\r' || s[0] == '\n') return true;
    auto trimmed = text::trim(s);
    return trimmed && !trimmed->empty() && std::string_view("=+-@").find((*trimmed)[0]) != s.npos;
}

inline void field(std::string& out, const std::string& s, char sep, formulas mode) {
    const bool prefix = mode == formulas::prefix_apostrophe && needs_prefix(s);
    if (!prefix && !s.empty() && s.find(sep) == s.npos && s.find_first_of("\"\r\n") == s.npos &&
        s.compare(0, 3, "\xef\xbb\xbf") != 0) {
        out += s;
        return;
    }
    out += '"';
    if (prefix) out += '\'';
    for (char c : s) {
        if (c == '"') out += '"';
        out += c;
    }
    out += '"';
}

inline void markdown_field(std::string& out, std::string_view s) {
    for (std::size_t i = 0; i < s.size(); ++i) {
        switch (s[i]) {
        case '\r':
            if (i + 1 < s.size() && s[i + 1] == '\n') ++i;
            out += "<br>";
            break;
        case '\n': out += "<br>"; break;
        case '|': out += "&#124;"; break;
        case '&': out += "&amp;"; break;
        case '<': out += "&lt;"; break;
        case '>': out += "&gt;"; break;
        case '\\': case '*': case '_': case '~': case '\x60': case '[': case ']':
            out += '\\';
            out += s[i];
            break;
        default: out += s[i]; break;
        }
    }
}

} // namespace detail

class sheet {
    row header_;
    std::vector<row> rows_;
    limits cap_;
    std::size_t bytes_ = 0;

    explicit sheet(limits cap) : cap_(cap) {}

    std::string delimited(char sep, formulas mode) const {
        std::string out;
        auto write = [&](const row& values) {
            for (std::size_t i = 0; i < values.size(); ++i) {
                if (i) out += sep;
                detail::field(out, values[i], sep, mode);
            }
            out += sep == ',' ? "\r\n" : "\n";
        };
        write(header_);
        for (const auto& values : rows_) write(values);
        return out;
    }

public:
    static result<sheet> make(row names, limits cap = {}, issue* problem = nullptr) {
        if (problem) *problem = {};
        if (names.empty()) return detail::fail(problem, 1, 1, "Missing header");
        if (names.size() > cap.columns || names.size() > cap.cells)
            return detail::fail(problem, 1, 0, "Too many columns", errc::too_large);
        sheet out(cap);
        std::set<std::string_view> seen;
        for (std::size_t i = 0; i < names.size(); ++i) {
            const auto& name = names[i];
            if (name.size() > cap.bytes - out.bytes_)
                return detail::fail(problem, 1, i + 1, "Header too large", errc::too_large);
            auto trimmed = text::trim(name);
            if (!trimmed || trimmed->empty() || name.find('\0') != name.npos)
                return detail::fail(problem, 1, i + 1, "Empty or invalid column name");
            if (!seen.insert(name).second)
                return detail::fail(problem, 1, i + 1, "Duplicate column name");
            out.bytes_ += name.size();
        }
        out.header_ = std::move(names);
        return out;
    }

    const row& header() const noexcept { return header_; }
    const std::vector<row>& rows() const noexcept { return rows_; }

    result<std::size_t> column(std::string_view name) const {
        for (std::size_t i = 0; i < header_.size(); ++i)
            if (header_[i] == name) return i;
        return errc::not_found;
    }

    result<void> append(row values, issue* problem = nullptr) {
        if (problem) *problem = {};
        const auto record = rows_.size() + 2, width = header_.size();
        if (values.size() != width || !width)
            return detail::fail(problem, record, (values.size() < width ? values.size() : width) + 1,
                                "Wrong field count");
        if (rows_.size() >= cap_.rows || record > cap_.cells / width)
            return detail::fail(problem, record, 1, "Row or cell limit exceeded", errc::too_large);
        auto total = bytes_;
        for (std::size_t i = 0; i < width; ++i) {
            if (values[i].size() > cap_.bytes - total)
                return detail::fail(problem, record, i + 1, "Table too large", errc::too_large);
            if (values[i].find('\0') != std::string::npos || !text::valid(values[i]))
                return detail::fail(problem, record, i + 1, "Invalid UTF-8 or NUL");
            total += values[i].size();
        }
        rows_.push_back(std::move(values));
        bytes_ = total;
        return {};
    }

    std::string csv(formulas mode = formulas::preserve) const { return delimited(',', mode); }
    std::string tsv(formulas mode = formulas::preserve) const { return delimited('\t', mode); }

    std::string markdown() const {
        std::string out;
        auto write = [&](const row& values) {
            out += '|';
            for (const auto& value : values) {
                out += ' ';
                detail::markdown_field(out, value);
                out += " |";
            }
            out += '\n';
        };
        write(header_);
        out += '|';
        for (std::size_t i = 0; i < header_.size(); ++i) out += " --- |";
        out += '\n';
        for (const auto& values : rows_) write(values);
        return out;
    }
};

// Strict rectangular CSV or TSV. Keep line endings inside quoted fields verbatim.
inline result<sheet> parse(std::string_view input, char delimiter = ',', issue* problem = nullptr,
                           limits cap = {}) {
    if (problem) *problem = {};
    if (delimiter != ',' && delimiter != '\t')
        return detail::fail(problem, 0, 0, "Unsupported delimiter", errc::invalid_argument);
    if (input.size() > cap.bytes) return detail::fail(problem, 0, 0, "Input too large", errc::too_large);
    if (input.substr(0, 3) == "\xef\xbb\xbf") input.remove_prefix(3);
    result<sheet> out = errc::invalid_data;
    auto newline = [&](std::size_t& pos) {
        if (input[pos++] == '\r' && pos < input.size() && input[pos] == '\n') ++pos;
    };
    std::size_t pos = 0, record = 1;
    while (pos < input.size()) {
        if (input[pos] == '\r' || input[pos] == '\n') {
            newline(pos);
            continue;
        }
        row fields;
        for (;;) {
            const auto col = fields.size() + 1;
            if (col > cap.columns || col > cap.cells)
                return detail::fail(problem, record, col, "Too many columns", errc::too_large);
            std::string value;
            if (pos < input.size() && input[pos] == '"') {
                ++pos;
                for (;;) {
                    const auto end = input.find('"', pos);
                    if (end == input.npos) return detail::fail(problem, record, col, "Unclosed quote");
                    value.append(input.data() + pos, end - pos);
                    pos = end + 1;
                    if (pos == input.size() || input[pos] != '"') break;
                    value += '"';
                    ++pos;
                }
                if (pos < input.size() && input[pos] != delimiter && input[pos] != '\r' && input[pos] != '\n')
                    return detail::fail(problem, record, col, "Text after closing quote");
            } else {
                const auto start = pos;
                while (pos < input.size() && input[pos] != delimiter &&
                       input[pos] != '\r' && input[pos] != '\n') {
                    if (input[pos] == '"') return detail::fail(problem, record, col, "Quote in unquoted field");
                    ++pos;
                }
                value.assign(input.data() + start, pos - start);
            }
            fields.push_back(std::move(value));
            if (pos == input.size() || input[pos] != delimiter) break;
            ++pos;
        }
        if (pos < input.size()) newline(pos);
        if (!out) {
            out = sheet::make(std::move(fields), cap, problem);
            if (!out) return out.error();
        } else {
            auto added = out->append(std::move(fields), problem);
            if (!added) return added.error();
        }
        ++record;
    }
    if (!out) return detail::fail(problem, 1, 1, "Missing header");
    return out;
}

} // namespace cpx::table
