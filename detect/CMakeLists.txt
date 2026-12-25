# camhive-detect and its confinement test. build.sh passes LIBS, the prefix
# with the static libraries, and the toolchain; see tools/build-detect.sh.
cmake_minimum_required(VERSION 3.15)
project(camhive-detect CXX)
set(CMAKE_CXX_STANDARD 17)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_CXX_EXTENSIONS ON)
set(LIBS "" CACHE PATH "prefix of the static FFmpeg, libjpeg-turbo and ncnn")
set(DETECT_VERSION dev CACHE STRING "what the binary reports as its version")
option(DETECT_ASAN "AddressSanitizer and UBSan, without confinement: tests only" OFF)

add_compile_options(-Wall -Wextra -Werror)
if(DETECT_ASAN)
  add_compile_options(-fsanitize=undefined -fno-sanitize-recover=undefined)
  # The runtimes go in too: the machine that runs the tests has other versions.
  add_link_options(-fsanitize=address,undefined -static-libasan -static-libubsan)
  set(confine src/confine_none.cc)
else()
  add_compile_options(-fPIE)
  add_link_options(-pie -static-libstdc++ -static-libgcc -Wl,-z,relro,-z,now,-z,noexecstack,--gc-sections)
  set(confine src/confine_linux.cc)
  add_executable(confine_test test/confine_test.cc src/confine_linux.cc)
endif()

# The self-test's pictures as byte arrays.
set(fixtures "${CMAKE_CURRENT_BINARY_DIR}/fixtures.h")
set(text "#pragma once\n#include <cstdint>\n")
foreach(name person.h264 person.h265 person.jpg)
  set_property(DIRECTORY APPEND PROPERTY CMAKE_CONFIGURE_DEPENDS "${CMAKE_CURRENT_SOURCE_DIR}/testdata/${name}")
  file(READ "testdata/${name}" hex HEX)
  string(REGEX REPLACE "(..)" "0x\\1," bytes "${hex}")
  string(REPLACE "." "_" symbol "${name}")
  string(APPEND text "constexpr uint8_t ${symbol}[] = {${bytes}};\n")
endforeach()
file(WRITE "${fixtures}.new" "${text}")
configure_file("${fixtures}.new" "${fixtures}" COPYONLY)

find_package(ncnn REQUIRED CONFIG PATHS "${LIBS}/lib/cmake/ncnn" NO_DEFAULT_PATH)
add_library(parts STATIC
  src/wire.cc src/bitstream.cc src/decode.cc src/decode_video.cc src/decode_jpeg.cc
  src/picture.cc src/nanodet.cc src/selftest.cc ${confine})
target_include_directories(parts PRIVATE "${CMAKE_CURRENT_BINARY_DIR}")
target_include_directories(parts SYSTEM PUBLIC "${LIBS}/include")
target_link_libraries(parts PUBLIC ncnn
  "${LIBS}/lib/libavcodec.a" "${LIBS}/lib/libavutil.a" "${LIBS}/lib/libturbojpeg.a" m)

add_executable(camhive-detect src/main.cc)
target_compile_definitions(camhive-detect PRIVATE DETECT_VERSION="${DETECT_VERSION}")
target_link_libraries(camhive-detect PRIVATE parts)

add_executable(unit_test test/unit_test.cc)
target_link_libraries(unit_test PRIVATE parts)
