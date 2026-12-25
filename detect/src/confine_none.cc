// For the AddressSanitizer build only, whose runtime needs files, signals and
// /proc. CMakeLists.txt takes this file for nothing else.
#include "confine.h"

Confinement confine() { return {}; }
