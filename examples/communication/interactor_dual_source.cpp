#include "testlib.h"
#include <fstream>
#include <iostream>
int main(int argc, char** argv) {
    if (argc != 6) return 3;
    registerInteraction(4, argv);
    const long long value = inf.readLong();
    std::cout << "A " << value << std::endl;
    const long long first = ouf.readLong();
    if (first != value * 2) quitf(_wa, "Phase A: expected %lld, found %lld", value * 2, first);
    // A has its own stdin/stdout. B has different streams and starts only
    // after A exits; the interactor remains alive and retains 'first'.
    std::ifstream fromB(argv[4]);
    std::ofstream toB(argv[5]);
    toB << "B " << first << std::endl;
    long long final;
    if (!(fromB >> final)) quitf(_wa, "Phase B: missing reply");
    const long long answer = ans.readLong();
    if (final != answer) quitf(_wa, "Phase B: expected %lld, found %lld", answer, final);
    quitf(_ok, "A and B accepted");
}
