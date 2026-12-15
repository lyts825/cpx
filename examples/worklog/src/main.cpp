#include <cpx/process_args.hpp>
#include <cpx/codec.hpp>
#include <cpx/date.hpp>
#include <cpx/decimal.hpp>
#include <cpx/diag.hpp>
#include <cpx/fs.hpp>
#include <cpx/glob.hpp>
#include <cpx/table.hpp>
#include <cpx/text.hpp>

#include <algorithm>
#include <cstdio>
#include <map>
#include <optional>
#include <string>
#include <vector>
#ifdef _WIN32
#include <fcntl.h>
#include <io.h>
#endif

using hours = cpx::decimal::fixed<2>;

struct group {
    std::string label;
    std::size_t count = 0;
    hours sum;
};

static int fail(const char* code, const std::string& message) {
    return cpx::diag::error(code).message(message).exit(2);
}

int main(int argc, char** argv) {
    using cpx::args::kind;
    cpx::args::issue issue;
    auto args = cpx::args::parse_main(argc, argv, {
        {"help", 'h'}, {"week", 'w', kind::value}, {"match", 'm', kind::many},
        {"format", 'f', kind::value}, {"input", 'i', kind::value}, {"base64", 'b'}, {"save", 's'}
    }, &issue);
    if (!args) return fail("ARGUMENT", std::string(issue.message) + " at argument " + std::to_string(issue.index));
    if (args->has("help")) {
        std::puts("worklog [--week YYYY-MM-DD] [--match GLOB]... [--format md|csv|tsv]\n"
                  "        [--input DIR (native only)] [--base64] [--save]");
        return 0;
    }
    if (!args->positionals().empty()) return fail("ARGUMENT", "Unexpected argument. Use --help.");
    const std::string format(args->get("format").value_or("md"));
    if (format != "md" && format != "csv" && format != "tsv")
        return fail("FORMAT", "Choose md, csv or tsv.");
    std::optional<cpx::date::day> week;
    if (auto value = args->get("week")) {
        auto date = cpx::date::parse(*value);
        if (!date) return fail("WEEK", "Expected a date in YYYY-MM-DD format.");
        week = date->start_of_week();
    }

    auto patterns = args->values("match");
    if (patterns.empty()) patterns.emplace_back("*.csv");
    std::vector<cpx::glob::pattern> filters;
    for (const auto& mask : patterns) {
        auto pattern = cpx::glob::compile(mask);
        if (!pattern || mask.find('/') != mask.npos)
            return fail("PATTERN", "Use a file name pattern without directories.");
        filters.push_back(std::move(*pattern));
    }
#ifdef __wasi__
    if (args->has("input")) return fail("INPUT", "Use --allow-dir input=DIR on the host.");
#endif
    auto input = cpx::fs::dir("input", std::string(args->get("input").value_or("input")));
    auto names = input.list();
    if (!names) return fail("INPUT", "Cannot list the input directory. Check read access.");

    std::map<std::pair<cpx::date::day, std::string>, group> groups;
    std::size_t files = 0, entries = 0;
    hours total;
    for (const auto& name : *names) {
        if (std::none_of(filters.begin(), filters.end(), [&](const auto& f) { return f.matches(name); }))
            continue;
        ++files;
        auto data = input.read_text(name);
        if (!data) return fail("READ", "Cannot read " + name);
        const bool tsv = name.size() >= 4 && name.compare(name.size() - 4, 4, ".tsv") == 0;
        cpx::table::issue where;
        auto sheet = cpx::table::parse(*data, tsv ? '\t' : ',', &where);
        if (!sheet) return fail("TABLE", name + " record " + std::to_string(where.record) +
            ", column " + std::to_string(where.column) + ": " + std::string(where.message));
        auto date_col = sheet->column("date");
        auto project_col = sheet->column("project");
        auto hours_col = sheet->column("hours");
        if (!date_col || !project_col || !hours_col)
            return fail("HEADER", name + " requires date, project and hours.");

        std::size_t record = 1;
        for (const auto& row : sheet->rows()) {
            ++record;
            auto date = cpx::date::parse(row[*date_col]);
            auto label = cpx::text::trim(row[*project_col]);
            auto key = cpx::text::key(row[*project_col]);
            auto value = hours::parse(row[*hours_col]);
            if (!date || !label || !key || key->empty() || !value ||
                value->units() < 0 || value->units() > 2400)
                return fail("ENTRY", name + " record " + std::to_string(record) +
                    " needs a valid date, a project name and 0.00 to 24.00 hours.");
            const auto monday = date->start_of_week();
            if (week && *week != monday) continue;
            auto& bucket = groups[{monday, *key}];
            if (!bucket.count) bucket.label = std::move(*label);
            auto subtotal = bucket.sum.add(*value);
            auto sum = total.add(*value);
            if (!subtotal || !sum) return fail("SUM", "Hours exceed the supported range.");
            bucket.sum = *subtotal;
            total = *sum;
            ++bucket.count;
            ++entries;
        }
    }
    if (!files) return fail("INPUT", "No file matched the selected patterns.");

    auto report = cpx::table::sheet::make({"week", "project", "entries", "hours"});
    if (!report) return fail("REPORT", "Cannot create the report.");
    for (const auto& [key, bucket] : groups) {
        if (!report->append({key.first.str(), bucket.label, std::to_string(bucket.count), bucket.sum.str()}))
            return fail("REPORT", "Report exceeds the table limits.");
    }
    if (!report->append({"", "Total", std::to_string(entries), total.str()}))
        return fail("REPORT", "Cannot append the total.");
    const auto prefix = cpx::table::formulas::prefix_apostrophe;
    std::string output = format == "csv" ? report->csv(prefix) :
                         format == "tsv" ? report->tsv(prefix) : report->markdown();
    if (args->has("save")) {
        auto out = cpx::fs::dir("out", "out", cpx::fs::access::manage);
        if (!out.atomic_write("weekly." + format, output))
            return fail("WRITE", "Create out and grant manage access before saving.");
    }
    if (args->has("base64")) output = cpx::codec::base64_encode(output) + "\n";
#ifdef _WIN32
    if (_setmode(_fileno(stdout), _O_BINARY) < 0) return 3;
#endif
    return std::fwrite(output.data(), 1, output.size(), stdout) == output.size() &&
           std::fflush(stdout) == 0 ? 0 : 3;
}
