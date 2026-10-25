#include "testlib.h"
#include <iostream>
int main(int argc, char** argv) {
    registerInteraction(argc, argv);
    std::cout << inf.readLong() << std::endl;
    const long long result = ouf.readLong();
    const long long answer = ans.readLong();
    if (result != answer) quitf(_wa, "expected %lld, found %lld", answer, result);
    quitf(_ok, "Single run accepted");
}
