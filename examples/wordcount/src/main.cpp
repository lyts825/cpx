#include <cpx/app.hpp>
#include <cpx/embed.hpp>
#include <cpx/fs.hpp>
#include <cpx/task.hpp>

#include <cstdio>
#include <numeric>
#include <sstream>

size_t words(const std::string& line) {
    std::istringstream input(line);
    size_t count = 0;
    for (std::string word; input >> word;) ++count;
    return count;
}

int main(int argc, char** argv) {
    bool save = false;
    std::string file;
    for (int i = 1; i < argc; ++i) {
        if (std::string_view(argv[i]) == "--save") save = true;
        else if (file.empty()) file = argv[i];
        else {
            std::fputs("usage: wordcount [filename] [--save]\n", stderr);
            return 2;
        }
    }
    auto text = file.empty() ? cpx::embed::text("example.txt")
                             : cpx::fs::dir("input", "./input").read_text(file);
    if (!text) {
        std::fputs("Cannot read input. Check the input directory and file name.\n", stderr);
        return 1;
    }
    std::istringstream input(*text);
    std::vector<std::string> lines;
    for (std::string line; std::getline(input, line);) lines.push_back(std::move(line));
    auto counts = cpx::task::map(lines, words);
    auto total = std::accumulate(counts.begin(), counts.end(), size_t{0});

    auto app = cpx::app::current();
    std::string report = std::string(app.name()) + " " + std::string(app.version())
        + " lines=" + std::to_string(lines.size()) + " words=" + std::to_string(total) + "\n";
    if (save) {
        auto out = cpx::fs::dir("out", "./out", cpx::fs::access::write);
        if (!out.write_text("report.txt", report)) {
            std::fputs("Cannot save report.txt. Check the out directory and write access.\n", stderr);
            return 1;
        }
    }
    std::fputs(report.c_str(), stdout);
}
