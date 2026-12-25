# shellcheck shell=bash
# The toolchains of camhive-detect's targets and how each library is built.
# Sourced by build.sh, which sets src (the unpacked sources), work (the
# target's work directory) and jobs. A change here builds the libraries anew.
#
# The libraries are static, and without anything that one keyframe or one
# JPEG and one inference thread do not need: no network code, no threads, no
# programs, no GPL parts.

# toolchain TARGET sets the compilers and what each build system calls the
# target. A further target (Windows with llvm-mingw) is one more case here
# and its toolchain in the Dockerfile.
toolchain() {
  prefix="" # of the cross compiler and its binutils
  asan=OFF
  cflags="-O3 -fPIC -fstack-protector-strong -D_FORTIFY_SOURCE=2 -ffunction-sections -fdata-sections"
  case "$1" in
    linux/amd64) system=Linux cpu=x86_64 ;;
    linux/arm64) system=Linux cpu=aarch64 prefix=aarch64-linux-gnu- ;;
    linux/amd64-asan) system=Linux cpu=x86_64 asan=ON cflags="-O1 -g -fPIC -fno-omit-frame-pointer -fsanitize=address" ;;
    *) echo "unknown target $1: want linux/amd64, linux/arm64 or linux/amd64-asan" >&2; exit 1 ;;
  esac
  cat > "$work/toolchain.cmake" <<CMAKE
set(CMAKE_SYSTEM_NAME $system)
set(CMAKE_SYSTEM_PROCESSOR $cpu)
set(CMAKE_C_COMPILER ${prefix}gcc)
set(CMAKE_CXX_COMPILER ${prefix}g++)
set(CMAKE_FIND_ROOT_PATH $work/lib)
set(CMAKE_FIND_ROOT_PATH_MODE_PROGRAM NEVER)
CMAKE
}

build_ffmpeg() {
  local extra=()
  [ -z "$prefix" ] || extra+=(--enable-cross-compile --cross-prefix="$prefix")
  [ "$asan" = OFF ] || extra+=(--disable-x86asm --disable-inline-asm --extra-ldflags=-fsanitize=address)
  "$src"/ffmpeg-*/configure --prefix="$work/lib" --arch="$cpu" --target-os="${system,,}" "${extra[@]}" --extra-cflags="$cflags" \
    --disable-everything --disable-autodetect --disable-network --disable-programs --disable-doc --disable-debug \
    --disable-avdevice --disable-avformat --disable-avfilter --disable-swscale --disable-swresample \
    --disable-pthreads --disable-iamf --enable-pic --enable-static --disable-shared \
    --enable-decoder=h264,hevc
  if grep -E '^#define CONFIG_(GPL|NONFREE|VERSION3|NETWORK) 1' config.h; then echo "not the LGPL build without network"; exit 1; fi
  local parts
  parts="$(grep -oP '^#define CONFIG_\K\w+_(DECODER|ENCODER|DEMUXER|MUXER|PROTOCOL|HWACCEL)(?= 1)' config_components.h | sort | paste -sd' ')"
  [ "$parts" = "H264_DECODER HEVC_DECODER" ] || { echo "built other parts than the two decoders: $parts"; exit 1; }
  make -j"$jobs"
  make install
}

cmake_install() { # cmake_install SOURCE OPTION...
  cmake "$1" -DCMAKE_TOOLCHAIN_FILE="$work/toolchain.cmake" -DCMAKE_BUILD_TYPE=Release \
    -DCMAKE_INSTALL_PREFIX="$work/lib" -DCMAKE_INSTALL_LIBDIR=lib \
    -DCMAKE_C_FLAGS="$cflags" -DCMAKE_CXX_FLAGS="$cflags" -DCMAKE_C_FLAGS_RELEASE=-DNDEBUG -DCMAKE_CXX_FLAGS_RELEASE=-DNDEBUG "${@:2}"
  make -j"$jobs"
  make install
}

build_jpeg() {
  local simd=ON
  [ "$asan" = OFF ] || simd=OFF
  cmake_install "$src"/libjpeg-turbo-* -DENABLE_SHARED=OFF -DWITH_ARITH_DEC=OFF -DWITH_ARITH_ENC=OFF \
    -DWITH_TOOLS=OFF -DWITH_TESTS=OFF -DWITH_SIMD=$simd -DREQUIRE_SIMD=$simd
}

# The layers of ncnn that are built: those the model's .param names, and those
# ncnn puts in between them or builds others from (packing, padding, casts,
# activations). A model with another layer fails to load, and the self-test
# runs every one.
ncnn_layers="BinaryOp Concat Convolution ConvolutionDepthWise Input Interp Permute Pooling Reshape ShuffleChannel Sigmoid Slice Split
  Bias Cast Clip Crop Flatten HardSwish InnerProduct Mish Packing Padding ReLU Scale"

build_ncnn() {
  local off=() class
  for class in $(grep -oP '^ncnn_add_layer\(\K\w+' "$src/ncnn/src/CMakeLists.txt"); do
    [[ " ${ncnn_layers//$'\n'/ } " == *" $class "* ]] || off+=("-DWITH_LAYER_${class,,}=OFF")
  done
  cmake_install "$src/ncnn" "${off[@]}" -DNCNN_INT8=OFF -DNCNN_WEIGHT_QUANT=OFF -DNCNN_BF16=OFF \
    -DNCNN_VULKAN=OFF -DNCNN_OPENMP=OFF -DNCNN_THREADS=OFF -DNCNN_C_API=OFF \
    -DNCNN_BUILD_TOOLS=OFF -DNCNN_BUILD_EXAMPLES=OFF -DNCNN_BUILD_BENCHMARK=OFF -DNCNN_BUILD_TESTS=OFF \
    -DNCNN_PIXEL_ROTATE=OFF -DNCNN_PIXEL_AFFINE=OFF -DNCNN_PIXEL_DRAWING=OFF
}
